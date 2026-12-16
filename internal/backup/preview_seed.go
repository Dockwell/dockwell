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
	"math"
	"os"
	"path/filepath"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// The source is on this server. During planning the target doesn't exist
// yet, so measure the source's Docker filesystem and recheck the actual
// target immediately before writing. Unknown sizes and overflow fail closed.
func previewRoom(unpacked int64, d drillDisk) int64 {
	reserve := max(d.size/10, 2<<30)
	if d.size <= 0 || unpacked <= 0 || unpacked > (math.MaxInt64-reserve)/3 {
		return 0
	}
	return 3*unpacked + reserve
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
	p.PreviewSeedBytes, p.PreviewFreeBytes = previewRoom(m.Unpacked, d), d.free
	if err != nil || p.PreviewSeedBytes == 0 || d.free < p.PreviewSeedBytes {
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
	need := previewRoom(m.Unpacked, d)
	others := s.Preview.GetOtherReservedBytes()
	if err != nil || need == 0 || need > s.Preview.GetReservedBytes() || others < 0 || d.free < others || d.free-others < need {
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
		verify = `SELECT count(*) FROM pg_catalog.pg_authid WHERE rolname<>current_user AND (rolcanlogin OR rolpassword IS NOT NULL);`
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

// PreviewAuthSetting returns only a recognized setting name, never an
// argument's value. The planner checks source settings and the loader repeats
// the check on the resolved container, including variable-backed init args.
func PreviewAuthSetting(app *resourcev1.Container) string {
	for _, key := range []string{"POSTGRES_HOST_AUTH_METHOD", "POSTGRES_INITDB_ARGS_FILE"} {
		if _, ok := app.GetEnv()[key]; ok {
			return key
		}
	}
	for _, args := range [][]string{app.GetCommand(), app.GetEntrypoint(), {app.GetEnv()["POSTGRES_INITDB_ARGS"]}} {
		for _, arg := range args {
			for _, word := range strings.Fields(arg) {
				name, _, _ := strings.Cut(strings.Trim(word, "'\""), "=")
				if strings.HasPrefix(name, "-A") {
					return "-A"
				}
				name = strings.TrimPrefix(name, "-c")
				name = strings.ToLower(strings.ReplaceAll(name, "_", "-"))
				name = strings.TrimPrefix(name, "--loose-")
				switch strings.TrimLeft(name, "-") {
				case "hba-file":
					return "hba_file"
				case "password-encryption":
					return "password_encryption"
				case "skip-grant-tables", "skip-networking", "default-authentication-plugin", "authentication-policy", "auth", "auth-host", "auth-local":
					return "--" + strings.TrimLeft(name, "-")
				}
			}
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
