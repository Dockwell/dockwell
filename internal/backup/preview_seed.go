// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	engines "github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// The source is on this server. During planning the target doesn't exist
// yet, so measure the source's Docker filesystem and recheck the actual
// target immediately before writing. Unknown sizes and overflow fail closed.
func previewRoom(unpacked int64, d drillDisk) (need, available int64) {
	// Subtract the filesystem reserve once from the server's capacity.
	// We have no per-loader progress counter, so other active restores
	// still count at their full estimated data size.
	reserve := max(d.size/10, 2<<30)
	if d.size <= 0 || unpacked <= 0 || unpacked > (math.MaxInt64-reserve)/3 {
		return 0, 0
	}
	return 3 * unpacked, max(d.free, reserve) - reserve
}

func previewManifest(s Seed, m *Manifest) string {
	if m == nil || m.Environment != s.From.Scope || m.Volume != s.From.Name || m.SHA256 == "" || m.SHA256 != s.Preview.GetSha256() || m.Size != s.Preview.GetStoredBytes() || m.Size <= 0 || m.Size > 20<<30 {
		return "backup_unavailable"
	}
	if m.Method != resource.BackupDump || !isDump(m.Format) || m.OneDatabase != "" || m.RetiredDatabase {
		return "not_cluster_dump"
	}
	k := kindOfImage(s.App.GetImage())
	if k == nil || k != kindNamed(m.Database) || k != kindOfImage(m.Image) || (k.name != "PostgreSQL" && k.name != "MySQL" && k.name != "MariaDB") {
		return "unsupported_engine"
	}
	_, pin, _ := strings.Cut(s.App.GetImage(), "@")
	_, written, _ := strings.Cut(m.Image, "@")
	if !strings.HasPrefix(pin, "sha256:") || len(pin) != 71 || written != "" && pin != written || written == "" && !k.sameSeries(m.Image, s.App.GetImage()) {
		return "different_release"
	}
	return ""
}

func (r *Runner) judgePreviewSeed(ctx context.Context, s Seed) resource.RestorePlan {
	p := resource.RestorePlan{Backup: s.Backup, From: s.From, IntoNew: true, Method: resource.BackupDump, Size: s.Preview.GetStoredBytes()}
	if setting := PreviewAuthSetting(s.App); setting != "" {
		p.PreviewEmptyReason = "unsafe_setting:" + setting
		return p
	}
	if done, err := r.seeded(s); err == nil && done {
		return p
	}
	m, _, err := r.backupIn(s.From, s.Backup)
	if err != nil {
		p.PreviewEmptyReason = "backup_unavailable"
		return p
	}
	p.Database, p.Taken, p.Reached = m.Database, m.Taken, m.Reached
	if why := previewManifest(s, m); why != "" {
		p.PreviewEmptyReason = why
		return p
	}
	t := volume.TargetOf(s.From)
	if _, err := r.Client.InspectVolume(ctx, t.Name); err != nil {
		p.PreviewEmptyReason = "backup_unavailable"
		return p
	}
	d, err := r.drillDiskOf(ctx, t)
	p.PreviewSeedBytes, p.PreviewFreeBytes = previewRoom(m.Unpacked, d)
	if err != nil || p.PreviewSeedBytes == 0 || p.PreviewFreeBytes < p.PreviewSeedBytes {
		p.PreviewEmptyReason = "insufficient_space"
	}
	return p
}

// seedPreview runs under the target volume lock. A fallback to empty is
// successful only after the loader is gone and the volume is known empty.
func (r *Runner) seedPreview(ctx context.Context, s Seed, t volume.Target) error {
	v, err := r.Client.InspectVolume(ctx, t.Name)
	if err != nil {
		return err
	}
	if identity := s.Preview.GetStorageIdentity(); identity == "" || v.Labels[docker.LabelPreviewStorageIdentity] != identity || !strings.HasPrefix(identity, s.Service.Scope+":") {
		return errors.New("the database volume does not belong to this preview generation")
	}
	if err := r.fleetVolumeIdle(ctx, t.Name); err != nil {
		return err
	}
	if err := r.seedIsNew(ctx, s, t); err != nil {
		return err
	}
	if err := os.MkdirAll(r.dir(s.to()), 0o700); err != nil {
		return err
	}
	done, err := r.seeded(s)
	if err != nil {
		return err
	}
	why := s.Preview.GetEmptyReason()
	// A retry after verification writes nothing. A later admission failure
	// must not wipe the verified volume. Ownership refusals still apply.
	if done && (why == "" || why == "insufficient_space") {
		resource.Report(ctx, resource.Outcome{PreviewSeedResult: "verified"})
		return nil
	}
	if err := r.noteSeed(s, SeedFilling); err != nil {
		return err
	}
	if why == "" {
		why = r.tryPreviewSeed(ctx, s, t)
	}
	// helperDatabase cleans up synchronously, but a failed Docker removal
	// must block both the wipe and starting a networked service.
	cleanup, cancel := resource.Finishing(ctx, r.helperCleanup()+measureWait)
	defer cancel()
	if err := r.fleetVolumeIdle(cleanup, t.Name); err != nil {
		return err
	}
	if why != "" {
		if _, err := r.tool(cleanup, t, "empty", docker.Streams{}); err != nil {
			return err
		}
		if err := r.noteSeed(s, SeedEmpty+why); err != nil {
			return err
		}
		resource.Report(ctx, resource.Outcome{PreviewSeedResult: why})
		return nil
	}
	if err := r.noteSeed(s, SeedDone); err != nil {
		return err
	}
	resource.Report(ctx, resource.Outcome{PreviewSeedResult: "verified"})
	return nil
}

// SeedEmpty records the refusal separately from a completed restore.
const SeedEmpty = "empty:"

func (r *Runner) tryPreviewSeed(ctx context.Context, s Seed, t volume.Target) string {
	if setting := PreviewAuthSetting(s.App); setting != "" {
		return "unsafe_setting:" + setting
	}
	m, file, err := r.backupIn(s.From, s.Backup)
	if err != nil {
		return "backup_unavailable"
	}
	if why := previewManifest(s, m); why != "" {
		return why
	}
	if err := checkWithin(ctx, file, m, verifierOf(m)); err != nil {
		return "backup_unavailable"
	}
	d, err := r.drillDiskOf(ctx, t)
	need, available := previewRoom(m.Unpacked, d)
	others := s.Preview.GetOtherReservedBytes()
	if err != nil || need == 0 || need > s.Preview.GetReservedBytes() || others < 0 || available < others || available-others < need {
		return "insufficient_space"
	}
	if err := r.seedDump(ctx, s, t, m, file); err != nil {
		if errors.Is(err, errPreviewLogins) {
			return "login_verification_failed"
		}
		return "restore_failed"
	}
	return ""
}

var errPreviewLogins = errors.New("the preview database logins could not be verified")

// The dump may replace even root's authentication data. For MySQL and
// MariaDB reset it in the same authenticated session that loads the dump.
// No source credential is needed. Generated passwords travel on stdin.
func (r *Runner) loadPreview(ctx context.Context, db *database, s Seed, dump io.Reader) error {
	env := s.App.GetEnv()
	postgres := db.kind.name == "PostgreSQL"
	pw := cmp.Or(env["MARIADB_ROOT_PASSWORD"], env["MYSQL_ROOT_PASSWORD"])
	if postgres {
		pw = env["POSTGRES_PASSWORD"]
	}
	if len(pw) < 20 || strings.Trim(pw, "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return errPreviewLogins
	}
	if postgres {
		if err := r.loadDump(ctx, db, dump); err != nil {
			return err
		}
	} else {
		gz, err := gzip.NewReader(dump)
		if err != nil {
			return err
		}
		defer gz.Close()
		reset := "\nFLUSH PRIVILEGES;\nALTER USER 'root'@'localhost' IDENTIFIED BY '" + pw + "';\n"
		if db.kind.name == "MySQL" {
			reset += "ALTER USER 'root'@'localhost' DISCARD OLD PASSWORD;\n"
		}
		if err := r.loadPlain(ctx, db, io.MultiReader(gz, strings.NewReader(reset))); err != nil {
			return err
		}
	}
	resource.Progress(ctx, "Verifying preview database logins")
	if postgres {
		// Use pg_catalog explicitly and quote even unusual imported role names.
		reset := `SET search_path=pg_catalog;
 SELECT format('ALTER ROLE %I NOLOGIN PASSWORD NULL',rolname)
 FROM pg_authid WHERE rolname<>current_user AND (rolcanlogin OR rolpassword IS NOT NULL)
 \gexec
 ALTER ROLE CURRENT_USER LOGIN PASSWORD '` + pw + `';
 `
		if _, err := r.previewSQL(ctx, db, reset); err != nil {
			return err
		}
	} else if err := r.dropPreviewAccounts(ctx, db); err != nil {
		return err
	}
	verify := `SELECT IF(COUNT(*)=1 AND SUM(BINARY User='root' AND BINARY Host='localhost' AND authentication_string<>'' AND plugin IN ('caching_sha2_password','mysql_native_password'))=1,0,1) FROM mysql.user;`
	if db.kind.name == "MariaDB" {
		verify = `SELECT IF(COUNT(*)=1 AND SUM(BINARY User='root' AND BINARY Host='localhost'
 AND JSON_VALUE(Priv,'$.plugin')='mysql_native_password' AND JSON_VALUE(Priv,'$.authentication_string')<>''
 AND COALESCE(JSON_LENGTH(Priv,'$.auth_or'),0)<=1)=1,0,1) FROM mysql.global_priv WHERE ` + mariaAccount + `;`
	}
	if postgres {
		verify = `SELECT (SELECT count(*) FROM pg_catalog.pg_authid
 WHERE rolname<>current_user AND (rolcanlogin OR rolpassword IS NOT NULL))
 + (SELECT count(*) FROM pg_catalog.pg_hba_file_rules
 WHERE error IS NOT NULL OR (type <> 'local' AND auth_method IN ('trust','password','ident','peer')));`
	}
	if out, err := r.previewQuery(ctx, db, verify, postgres); err != nil || out != "0" {
		return errPreviewLogins
	}
	// Dropping imported accounts removes the definers of system views too.
	// Recreate the system accounts locally, locked and without passwords.
	if !postgres {
		definers := `CREATE USER 'mysql.infoschema'@'localhost' ACCOUNT LOCK;
GRANT SELECT ON *.* TO 'mysql.infoschema'@'localhost';
CREATE USER 'mysql.session'@'localhost' ACCOUNT LOCK;
GRANT SUPER ON *.* TO 'mysql.session'@'localhost';
GRANT SELECT ON mysql.user TO 'mysql.session'@'localhost';
GRANT SELECT ON performance_schema.* TO 'mysql.session'@'localhost';
CREATE USER 'mysql.sys'@'localhost' ACCOUNT LOCK;
GRANT TRIGGER ON sys.* TO 'mysql.sys'@'localhost';
GRANT SELECT ON sys.sys_config TO 'mysql.sys'@'localhost';`
		if db.kind.name == "MariaDB" {
			definers = `CREATE USER 'mariadb.sys'@'localhost' ACCOUNT LOCK;
GRANT SELECT, DELETE ON mysql.global_priv TO 'mariadb.sys'@'localhost';`
		}
		if _, err := r.previewSQL(ctx, db, definers); err != nil {
			return err
		}
	}
	// Rebuild only the preview's own links, after verifying the imported
	// credentials are gone and before allowing any network access.
	found, _ := s.data()
	for i, u := range s.Preview.GetUsers() {
		sql, err := found.Engine.PreviewUserSQL(u.GetName(), u.GetDatabase(), env[PreviewPasswordBinding(i)])
		if err != nil {
			return errPreviewLogins
		}
		if _, err := r.previewSQL(ctx, db, sql); err != nil {
			return err
		}
	}
	return nil
}

// PreviewPasswordBinding names a link's generated secret in a seed step.
func PreviewPasswordBinding(index int) string {
	return fmt.Sprintf("DOCKWELL_PREVIEW_PASSWORD_%d", index)
}

func (r *Runner) previewSQL(ctx context.Context, db *database, sql string) (string, error) {
	return r.previewQuery(ctx, db, sql, false)
}

func (r *Runner) previewQuery(ctx context.Context, db *database, sql string, tcp bool) (string, error) {
	cmd := myAdminShell + `; tool=mariadb; command -v "$tool" >/dev/null 2>&1 || tool=mysql; exec "$tool" -uroot -N -B --binary-mode=1`
	if db.kind.name == "PostgreSQL" {
		host := ""
		if tcp {
			host = "export PGHOST=127.0.0.1; "
		}
		cmd = pgAdminShell + "; " + host + `exec psql -X -qAt -v ON_ERROR_STOP=1 -U "${POSTGRES_USER:-postgres}" -d postgres -f -`
	}
	out := &capture{}
	code, err := r.Client.Exec(ctx, db.id, db.tool([]string{"sh", "-c", cmd}), docker.Streams{Stdin: strings.NewReader(sql), Stdout: out})
	if err != nil || code != 0 {
		return "", errPreviewLogins
	}
	return strings.TrimSpace(out.String()), nil
}

// MariaDB stores roles (including PUBLIC) in the account table. Roles
// have an empty host, cannot sign in and cannot be removed with DROP USER.
const mariaAccount = `NOT (Host='' AND COALESCE(JSON_VALUE(Priv,'$.is_role'),0)=1)`

// Hex avoids treating tabs, quotes or newlines in imported account names
// as SQL or row boundaries. No unauthenticated connection is ever used.
func (r *Runner) dropPreviewAccounts(ctx context.Context, db *database) error {
	table := "mysql.user WHERE "
	if db.kind.name == "MariaDB" {
		table = "mysql.global_priv WHERE " + mariaAccount + " AND "
	}
	rows, err := r.previewSQL(ctx, db, `SELECT CONCAT(HEX(User),':',HEX(Host)) FROM `+table+`NOT (BINARY User='root' AND BINARY Host='localhost');`)
	if err != nil {
		return err
	}
	var drops strings.Builder
	drops.WriteString("SET SESSION sql_mode='NO_BACKSLASH_ESCAPES';\n")
	for row := range strings.Lines(rows) {
		user, host, ok := strings.Cut(strings.TrimSpace(row), ":")
		u, ue := hex.DecodeString(user)
		h, he := hex.DecodeString(host)
		if !ok || ue != nil || he != nil {
			return errPreviewLogins
		}
		quote := func(b []byte) string { return "'" + strings.ReplaceAll(string(b), "'", "''") + "'" }
		fmt.Fprintf(&drops, "DROP USER %s@%s;\n", quote(u), quote(h))
	}
	_, err = r.previewSQL(ctx, db, drops.String())
	return err
}

// PreviewAuthSetting returns the incompatible setting, never its value.
// Check arguments before the environment so an expansion can't depend on
// a value that differs between the loader and the running preview.
func PreviewAuthSetting(app *resourcev1.Container) string {
	// Docker appends Cmd to Entrypoint. A shell and its -c may be split.
	if why := previewCommandSetting(slices.Concat(app.GetEntrypoint(), app.GetCommand())); why != "" {
		return why
	}
	for _, key := range slices.Sorted(maps.Keys(app.GetEnv())) {
		value := app.GetEnv()[key]
		switch key {
		case "POSTGRES_HOST_AUTH_METHOD", "POSTGRES_INITDB_ARGS_FILE", "POSTGRES_INITDB_WALDIR_FILE":
			return key
		case "POSTGRES_INITDB_WALDIR":
			if value != "" {
				db, ok := engines.FromSpec(&resourcev1.Service{Runs: &resourcev1.Service_App{App: app}})
				if !ok || db.Target == "" || !path.IsAbs(value) || !engines.Holds(db.Target, path.Clean(value)) {
					return key
				}
			}
		}
		if why := previewOption(value); why != "" {
			return why
		}
	}
	return ""
}

var previewQuotes = strings.NewReplacer("'", "", "\"", "", "\\", "")

// Look for code execution before interpreting -c as a PostgreSQL option.
// A wrapper, its flags and the program can span the entrypoint and command.
func previewWrapper(words []string) string {
	var program string
	for i, word := range words {
		if !strings.HasPrefix(word, "-") && !strings.Contains(word, "=") {
			base := path.Base(word)
			if strings.TrimRight(base, "0123456789.") == "python" {
				base = "python"
			}
			switch base {
			case "env", "su", "runuser", "sh", "bash", "ash", "dash", "zsh", "ksh", "fish", "perl", "python", "ruby", "awk", "gawk", "mawk":
				program = base
				if strings.HasSuffix(base, "awk") && strings.Contains(strings.Join(words[i+1:], ""), "system(") {
					return base + " system"
				}
				continue
			}
		}
		if program == "" || !strings.HasPrefix(word, "-") {
			continue
		}
		flag, _, _ := strings.Cut(word, "=")
		short := !strings.HasPrefix(flag, "--")
		// Options such as bash -o pipefail can precede -c.
		if program != "env" && short && strings.Contains(flag, "c") {
			return program + " -c"
		}
		if program == "env" && (flag == "--split-string" || short && strings.Contains(flag, "S")) {
			return "env -S"
		}
		if program != "env" && (flag == "--command" || flag == "--session-command") {
			return program + " -c"
		}
		switch program {
		case "perl", "python", "ruby", "awk", "gawk", "mawk", "ksh", "fish":
			if short && strings.ContainsAny(flag, "eE") {
				return program + " -e"
			}
		}
	}
	return ""
}

func previewCommandSetting(args []string) string {
	var words []string
	for _, arg := range args {
		arg = previewQuotes.Replace(arg)
		// Keep a PostgreSQL setting value in its original argument. A log
		// prefix, for example, can contain spaces and further '=' signs.
		if len(words) > 0 && words[len(words)-1] == "-c" && strings.Contains(arg, "=") {
			words = append(words, arg)
		} else {
			words = append(words, strings.Fields(arg)...)
		}
	}
	if setting := previewWrapper(words); setting != "" {
		return setting
	}
	for i, word := range words {
		if strings.Contains(word, "$") {
			return "$"
		}
		if setting := previewOption(word); setting != "" {
			return setting
		}
		// A PostgreSQL -c name=value pair is a server setting, not an
		// environment assignment. Its setting name was checked above.
		if name, _, ok := strings.Cut(word, "="); ok && variable.CheckName("variable", name) == nil {
			if i > 0 && words[i-1] == "-c" {
				continue
			}
			return name
		}
	}
	return ""
}

// Normalize MySQL's underscore and loose-option spellings. Inspect nested
// values too (for example a quoted option inside an init argument).
func previewOption(value string) string {
	value = previewQuotes.Replace(value)
	for _, word := range strings.FieldsFunc(value, func(r rune) bool {
		return r != '-' && r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		isFlag := strings.HasPrefix(word, "-")
		if at := strings.Index(word, "--"); at > 0 {
			word = word[at:]
		}
		if strings.HasPrefix(word, "-A") {
			return "-A"
		}
		name := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(word, "-c"), "_", "-"))
		name = strings.TrimLeft(name, "-")
		if strings.HasPrefix(word, "--") {
			name = strings.TrimPrefix(name, "loose-")
			name = strings.TrimPrefix(name, "enable-")
		}
		switch name {
		case "postgres-host-auth-method", "postgres-initdb-args":
			return strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
		case "hba-file", "password-encryption", "config-file":
			return strings.ReplaceAll(name, "-", "_")
		case "auth", "auth-host", "auth-local":
			if isFlag {
				return "--" + name
			}
		case "skip-networking", "default-authentication-plugin", "authentication-policy",
			"init-file", "plugin-load", "plugin-load-add", "defaults-file", "defaults-extra-file":
			return "--" + name
		}
		// MariaDB accepts unambiguous abbreviations from --skip-gr onward.
		const skipGrants = "skip-grant-tables"
		if len(name) >= len("skip-gr") && len(name) <= len(skipGrants) && name == skipGrants[:len(name)] {
			return "--" + name
		}
	}
	return ""
}

// ForgetPreviewSeeds runs after the generation's volume has been removed.
// Other files in this directory can belong to retained backups.
func (r *Runner) ForgetPreviewSeeds(ref resource.Ref) error {
	if ref.Kind != volume.Kind || !folderName(ref.Scope) || !folderName(ref.Name) {
		return errOutside
	}
	dir := r.dir(ref)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, "restore-into-") && strings.HasSuffix(name, ".json") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
