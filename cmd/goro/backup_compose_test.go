package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// backupCommandFromCompose reads the shell command the compose backup job runs
// (the x-backup-command anchor), so the test exercises the real text.
func backupCommandFromCompose(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read docker-compose.yml: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "x-backup-command:") {
			start = i + 1
			break
		}
	}
	if start == -1 {
		t.Fatal("docker-compose.yml has no x-backup-command anchor")
	}
	var parts []string
	for _, line := range lines[start:] {
		if !strings.HasPrefix(line, " ") {
			break
		}
		parts = append(parts, strings.TrimSpace(line))
	}
	cmd := strings.TrimSpace(strings.Join(parts, " "))
	if cmd == "" {
		t.Fatal("x-backup-command anchor is empty")
	}
	return cmd
}

// stubSQLite3 puts a fake sqlite3 on PATH that creates the .backup target file,
// or fails when FAIL_SQLITE3 is set.
func stubSQLite3(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
if [ -n "$FAIL_SQLITE3" ]; then exit 1; fi
case "$2" in
  ".backup "*) : > "${2#.backup }" ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "sqlite3"), []byte(script), 0o755); err != nil {
		t.Fatalf("write stub sqlite3: %v", err)
	}
	return bin
}

func runBackupCommand(t *testing.T, keep string, fail bool) (backups string, old []string, err error) {
	t.Helper()
	root := t.TempDir()
	backups = filepath.Join(root, "backups")
	data := filepath.Join(root, "data")
	for _, dir := range []string{backups, data} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	old = []string{
		"goro-20260101T000000.db",
		"goro-20260102T000000.db",
		"goro-20260103T000000.db",
		"goro-20260104T000000.db",
		"goro-20260105T000000.db",
	}
	for _, name := range old {
		if err := os.WriteFile(filepath.Join(backups, name), []byte("old"), 0o600); err != nil {
			t.Fatalf("write old snapshot: %v", err)
		}
	}
	// Files that do not match the snapshot pattern must never be touched.
	for _, name := range []string{"other.db", "goro-keep.db.bak", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(backups, name), []byte("keep"), 0o600); err != nil {
			t.Fatalf("write non-snapshot: %v", err)
		}
	}

	cmd := backupCommandFromCompose(t)
	cmd = strings.ReplaceAll(cmd, "/data/goro.db", filepath.Join(data, "goro.db"))
	cmd = strings.ReplaceAll(cmd, "/backups", backups)

	env := []string{
		"PATH=" + stubSQLite3(t) + ":" + os.Getenv("PATH"),
		"HOME=" + root,
	}
	if keep != "" {
		env = append(env, "GORO_BACKUP_KEEP="+keep)
	}
	if fail {
		env = append(env, "FAIL_SQLITE3=1")
	}
	script := filepath.Join(root, "backup.sh")
	if err := os.WriteFile(script, []byte(cmd), 0o700); err != nil {
		t.Fatalf("write backup script: %v", err)
	}
	c := exec.Command("sh", script)
	c.Env = env
	if out, err := c.CombinedOutput(); err != nil {
		return backups, old, fmt.Errorf("backup command failed: %w\n%s", err, out)
	}
	return backups, old, nil
}

func snapshotNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read backups dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

func TestBackupCommandPrunesOldSnapshots(t *testing.T) {
	tests := []struct {
		name     string
		keep     string
		fail     bool
		wantOld  []string // old snapshots that must survive
		wantNew  bool     // a fresh snapshot must exist
		wantKept []string // non-snapshot files that must survive
	}{
		{
			name:     "keeps newest N snapshots",
			keep:     "3",
			wantOld:  []string{"goro-20260104T000000.db", "goro-20260105T000000.db"},
			wantNew:  true,
			wantKept: []string{"goro-keep.db.bak", "notes.txt", "other.db"},
		},
		{
			name:     "default keeps 14",
			keep:     "",
			wantOld:  []string{"goro-20260101T000000.db", "goro-20260102T000000.db", "goro-20260103T000000.db", "goro-20260104T000000.db", "goro-20260105T000000.db"},
			wantNew:  true,
			wantKept: []string{"goro-keep.db.bak", "notes.txt", "other.db"},
		},
		{
			name:     "invalid keep falls back to default",
			keep:     "0",
			wantOld:  []string{"goro-20260101T000000.db", "goro-20260102T000000.db", "goro-20260103T000000.db", "goro-20260104T000000.db", "goro-20260105T000000.db"},
			wantNew:  true,
			wantKept: []string{"goro-keep.db.bak", "notes.txt", "other.db"},
		},
		{
			name:     "failed backup prunes nothing",
			keep:     "1",
			fail:     true,
			wantOld:  []string{"goro-20260101T000000.db", "goro-20260102T000000.db", "goro-20260103T000000.db", "goro-20260104T000000.db", "goro-20260105T000000.db"},
			wantNew:  false,
			wantKept: []string{"goro-keep.db.bak", "notes.txt", "other.db"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			backups, allOld, err := runBackupCommand(t, tc.keep, tc.fail)
			if tc.fail && err == nil {
				t.Fatal("backup command succeeded, want failure")
			}
			if !tc.fail && err != nil {
				t.Fatalf("%v", err)
			}
			got := snapshotNames(t, backups)

			var want []string
			want = append(want, tc.wantOld...)
			want = append(want, tc.wantKept...)
			if tc.wantNew {
				// The fresh snapshot is the one snapshot name not in the
				// pre-created set.
				for _, name := range got {
					if strings.HasPrefix(name, "goro-") && strings.HasSuffix(name, ".db") && !slices.Contains(allOld, name) {
						want = append(want, name)
					}
				}
			}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("backups dir = %v, want %v", got, want)
			}
		})
	}
}
