// Ротация копий deploy.sh (prune-backups.sh) и проверка «учение идёт» (common.sh) на настоящих временных папках.
package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func prune(t *testing.T, dir, drills string, keep ...string) string {
	t.Helper()
	out, err := exec.Command("sh", append([]string{"prune-backups.sh", dir, drills}, keep...)...).Output()
	if err != nil {
		t.Fatalf("prune-backups.sh: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func create(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestPruneBackupsKeepsNewestMonthLastsAndNamed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "back ups")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	kept := []string{
		"20260920T100000Z-bbbbbbbbbbbb.db",                                         // последняя в сентябре
		"20261015T100000Z-dddddddddddd.db", "20261015T100000Z-dddddddddddd.db-wal", // названа полным путём
		"20261020T100000Z-eeeeeeeeeeee.db",                                         // названа именем
		"20261025T100000Z-ffffffffffff.db", "20261025T100000Z-ffffffffffff.db-shm", // последняя в октябре
	}
	for i := 3; i <= 12; i++ { // десять новых (включая последнюю в ноябре)
		kept = append(kept, fmt.Sprintf("20261102T0000%02dZ-n%02d.db", i, i))
	}
	foreign := []string{"pull-20261101T000000Z.db", "notes.txt", "20261101.db", "20261101T000000Z-x.db.tmp"}
	drills := []string{"replica-drill-20261101T000000Z.db", "replica-drill-20261101T000000Z.db-wal",
		"replica-drill-20261102T000000Z.db.tmp"}
	removed := []string{
		"20260905T100000Z-aaaaaaaaaaaa.db", "20260905T100000Z-aaaaaaaaaaaa.db-wal", "20260905T100000Z-aaaaaaaaaaaa.db-shm",
		"20261001T100000Z-cccccccccccc.db",
		"20261010T100000Z-with space.db",
		"20261101T000000Z-n01.db",
		"20261102T000002Z-n02.db",
	}
	create(t, dir, kept...)
	create(t, dir, foreign...)
	create(t, dir, drills...)
	create(t, dir, removed...)
	// Каталог с именем replica-drill-*.db* не должен ломать drop-drills под set -e.
	drillDir := "replica-drill-20261103T000000Z.db.dir"
	if err := os.Mkdir(filepath.Join(dir, drillDir), 0o700); err != nil {
		t.Fatal(err)
	}

	keep := []string{filepath.Join(dir, "20261015T100000Z-dddddddddddd.db"), "/elsewhere/20261020T100000Z-eeeeeeeeeeee.db", ""}
	if got, want := prune(t, dir, "keep-drills", keep...), `{"ok":true,"backups":19,"removed":5,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("first run: %s, want %s", got, want)
	}
	want := slices.Concat(kept, foreign, drills, []string{drillDir})
	slices.Sort(want)
	if got := listDir(t, dir); !slices.Equal(got, want) {
		t.Fatalf("after first run:\n got %q\nwant %q", got, want)
	}

	// Повтор ничего не трогает: последние копии месяцев и названные остаются навсегда.
	if got, want := prune(t, dir, "keep-drills", keep...), `{"ok":true,"backups":14,"removed":0,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("second run: %s, want %s", got, want)
	}
	if got, want := prune(t, dir, "drop-drills", keep...), `{"ok":true,"backups":14,"removed":0,"drillFilesRemoved":3}`; got != want {
		t.Fatalf("drop-drills run: %s, want %s", got, want)
	}
	want = slices.Concat(kept, foreign, []string{drillDir})
	slices.Sort(want)
	if got := listDir(t, dir); !slices.Equal(got, want) {
		t.Fatalf("after drop-drills:\n got %q\nwant %q", got, want)
	}
}

func TestPruneBackupsFewOrNone(t *testing.T) {
	root := t.TempDir()
	if got, want := prune(t, filepath.Join(root, "missing"), "drop-drills"), `{"ok":true,"backups":0,"removed":0,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("missing dir: %s, want %s", got, want)
	}
	dir := filepath.Join(root, "backups")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := prune(t, dir, "drop-drills"), `{"ok":true,"backups":0,"removed":0,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("empty dir: %s, want %s", got, want)
	}
	few := []string{"20261101T000000Z-a.db", "20261101T000001Z-b.db", "20261101T000002Z-c.db", "20261101T000002Z-c.db-wal"}
	create(t, dir, few...)
	if got, want := prune(t, dir, "drop-drills"), `{"ok":true,"backups":3,"removed":0,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("three backups: %s, want %s", got, want)
	}
	if got := listDir(t, dir); !slices.Equal(got, few) {
		t.Fatalf("three backups: got %q, want %q", got, few)
	}
	if err := exec.Command("sh", "prune-backups.sh", dir, "drills").Run(); err == nil {
		t.Fatal("an unknown drills mode must be refused")
	}
}

// replica_drill_running находит учение на хосте и его restore/verify в контейнере, но не командную строку с шаблоном.
func TestReplicaDrillRunning(t *testing.T) {
	if _, err := exec.LookPath("pgrep"); err != nil {
		t.Skip("no pgrep")
	}
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	running := func() bool {
		t.Helper()
		// Шаблон стоит в командной строке вызывающего bash: он не должен найти сам себя.
		err := exec.Command("bash", "-c", `repo=$1; source "$1/deploy/common.sh"; replica_drill_running`,
			"bash", repo, `[r]eplica-drill(\.sh|-[0-9])`).Run()
		if err != nil && !isExit1(err) {
			t.Fatalf("replica_drill_running: %v", err)
		}
		return err == nil
	}
	if running() {
		t.Fatal("no drill runs, but replica_drill_running says it does")
	}
	script := filepath.Join(t.TempDir(), "replica-drill.sh")
	if err := os.WriteFile(script, []byte("read -r _ || true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{script},
		{"-c", "read -r _ || true", "/data/backups/replica-drill-20261101T000000Z.db"},
	} {
		drill := exec.Command("bash", args...)
		stdin, err := drill.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := drill.Start(); err != nil {
			t.Fatal(err)
		}
		found := running()
		stdin.Close()
		drill.Wait()
		if !found {
			t.Fatalf("drill %q runs, but replica_drill_running does not see it", args)
		}
	}
}

func isExit1(err error) bool {
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == 1
}
