// SPDX-License-Identifier: AGPL-3.0-only

package volumetool

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	postgresRecoveryFiles = []string{"standby.signal", "recovery.signal", "recovery.conf", "postmaster.pid", "postmaster.opts"}
	postgresConfigFiles   = []string{"postgresql.conf", "postgresql.auto.conf", "pg_hba.conf"}
)

// packPostgresCopy replaces just the replication settings in the archive and
// skips the files they refer to. It reads the original through a read-only mount.
func packPostgresCopy(w io.Writer, dir string, progress Progress) (Stats, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Stats{}, err
	}
	defer root.Close()
	cluster, err := postgresCluster(root)
	if err != nil {
		return Stats{}, err
	}
	data, err := root.OpenRoot(cluster)
	if err != nil {
		return Stats{}, err
	}
	defer data.Close()
	contents := make(map[string]string, len(postgresConfigFiles))
	for _, name := range postgresConfigFiles {
		clean, fi, err := cleanPostgresConfig(data, name)
		if err != nil {
			return Stats{}, err
		}
		if fi != nil {
			contents[filepath.Join(cluster, name)] = clean
		}
	}
	return packWithFilter(w, dir, progress, packFilter{
		contents: contents,
		skip: func(name string) bool {
			rel := name
			if cluster != "." {
				var inCluster bool
				rel, inCluster = strings.CutPrefix(name, cluster+"/")
				if !inCluster {
					return false
				}
			}
			return slices.Contains(postgresRecoveryFiles, rel) || strings.HasPrefix(rel, "pg_replslot/dw_rep_")
		},
	})
}

// preparePostgresCopy edits only the extracted volume, before it replaces the
// new database's empty volume. It also handles archives taken before export
// cleared the replication settings.
func preparePostgresCopy(target string) func(string, *tar.Header) error {
	return func(staging string, top *tar.Header) error {
		root, err := os.OpenRoot(staging)
		if err != nil {
			return err
		}
		defer root.Close()
		cluster, err := postgresCluster(root)
		if err != nil {
			return err
		}
		data, err := root.OpenRoot(cluster)
		if err != nil {
			return err
		}
		defer data.Close()
		if err := resetPostgresReplication(data); err != nil {
			return err
		}
		if cluster == target {
			return nil
		}
		return movePostgresCluster(root, data, cluster, target, top)
	}
}

func postgresCluster(root *os.Root) (string, error) {
	cluster := ""
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		for _, marker := range []string{"PG_VERSION", "global/pg_control"} {
			fi, err := root.Lstat(filepath.Join(name, marker))
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("can't read %s in the PostgreSQL copy", marker)
			}
		}
		if cluster != "" {
			return errors.New("the backup contains more than one PostgreSQL data directory")
		}
		cluster = name
		return fs.SkipDir
	})
	if err == nil && cluster == "" {
		err = errors.New("the backup has no complete PostgreSQL data directory")
	}
	return cluster, err
}

func resetPostgresReplication(data *os.Root) error {
	for _, name := range postgresRecoveryFiles {
		if err := data.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for _, name := range postgresConfigFiles {
		clean, fi, err := cleanPostgresConfig(data, name)
		if err != nil {
			return err
		}
		if fi != nil {
			if err := data.WriteFile(name, []byte(clean), fi.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	slots, err := fs.ReadDir(data.FS(), "pg_replslot")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, slot := range slots {
		if strings.HasPrefix(slot.Name(), "dw_rep_") {
			if err := data.RemoveAll(filepath.Join("pg_replslot", slot.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func cleanPostgresConfig(data *os.Root, name string) (string, fs.FileInfo, error) {
	fi, err := data.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4<<20 {
		return "", nil, fmt.Errorf("can't safely read %s in the old primary's data", name)
	}
	raw, err := data.ReadFile(name)
	if err != nil {
		return "", nil, err
	}
	var out strings.Builder
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && name != "pg_hba.conf" {
			key, _, _ := strings.Cut(strings.ToLower(fields[0]), "=")
			switch key {
			case "include", "include_if_exists", "include_dir":
				return "", nil, fmt.Errorf("%s loads another configuration file. Review the old primary's PostgreSQL configuration on an isolated server", name)
			case "primary_conninfo", "primary_slot_name", "synchronous_standby_names", "synchronous_commit", "synchronized_standby_slots",
				"sync_replication_slots", "restore_command", "archive_cleanup_command", "recovery_end_command",
				"promote_trigger_file", "archive_mode", "archive_command", "archive_library":
				continue
			}
			if strings.HasPrefix(key, "recovery_target") {
				continue
			}
		}
		// Keep the explicit rejects for old replica logins. Remove their
		// Dockwell-generated allow lines, which end with the slot's name.
		if name == "pg_hba.conf" && len(fields) == 7 && fields[0] == "host" && fields[1] == "replication" &&
			fields[4] == "scram-sha-256" && fields[5] == "#" && strings.HasPrefix(fields[2], "dw_rep_") && fields[6] == fields[2] {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(line)
	}
	return out.String(), fi, nil
}

func movePostgresCluster(root, data *os.Root, from, to string, top *tar.Header) error {
	if from == "." {
		temp, err := os.MkdirTemp(root.Name(), ".postgres-data-")
		if err != nil {
			return err
		}
		from = filepath.Base(temp)
		if err := movePostgresFiles(root, ".", from, from); err != nil {
			return err
		}
		if err := root.Chown(from, top.Uid, top.Gid); err != nil {
			return err
		}
		if err := root.Chmod(from, top.FileInfo().Mode()); err != nil {
			return err
		}
	}
	if to == "." {
		owner, err := data.Stat(".")
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(owner, "")
		if err != nil {
			return err
		}
		top.Uid, top.Gid, top.Mode = header.Uid, header.Gid, header.Mode
		if err := movePostgresFiles(root, from, ".", ""); err != nil {
			return err
		}
		return root.Remove(from)
	}
	if err := root.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if _, err := root.Lstat(to); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("the new PostgreSQL data directory is already present in the backup")
	}
	return root.Rename(from, to)
}

func movePostgresFiles(root *os.Root, from, to, except string) error {
	entries, err := fs.ReadDir(root.FS(), from)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == except {
			continue
		}
		dst := filepath.Join(to, entry.Name())
		if _, err := root.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("moving PostgreSQL's data directory would replace %s", dst)
		}
		if err := root.Rename(filepath.Join(from, entry.Name()), dst); err != nil {
			return err
		}
	}
	return nil
}
