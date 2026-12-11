// Ротация копий deploy.sh (prune-backups.sh) и проверка «учение идёт» (common.sh) на настоящих временных папках.
package deploy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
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
		kept = append(kept, fmt.Sprintf("20261102T0000%02dZ-%012x.db", i, i))
	}
	foreign := []string{"pull-20261101T000000Z.db", "notes.txt", "20261101.db", "20261101T000000Z-x.db.tmp"}
	// Ручные копии вне формата deploy.sh (<UTC>-<12 строчных hex>.db): ротация их не считает,
	// не удаляет, не вытесняет ими релизную копию из 10 новых и не делает «последней в месяце».
	manual := []string{
		"20261010T100000Z-with space.db",
		"20261012T120000Z-before-manual-repair.db", "20261012T120000Z-before-manual-repair.db-wal",
		"20261012T120000Z-before-manual-repair.db-shm",
		"20260930T235959Z-before-manual-repair.db", // старая маска делала её «последней в сентябре» и удаляла bbbb…
		"20261201T120000Z-before-manual-repair.db", // новее всех — старая маска выталкивала релизную из 10 новых
		"20261005T100000Z-ABCDEF012345.db",         // прописные hex — deploy.sh так не пишет
		"replica-drill-20261012T120000Z-before-manual-repair.db",
		"replica-drill-20261012T120000Z.db.before-manual-repair",
	}
	drills := []string{"replica-drill-20261101T000000Z.db", "replica-drill-20261101T000000Z.db-wal",
		"replica-drill-20261102T000000Z.db.tmp"}
	removed := []string{
		"20260905T100000Z-aaaaaaaaaaaa.db", "20260905T100000Z-aaaaaaaaaaaa.db-wal", "20260905T100000Z-aaaaaaaaaaaa.db-shm",
		"20261001T100000Z-cccccccccccc.db",
		"20261101T000000Z-000000000001.db",
		"20261102T000002Z-000000000002.db",
	}
	create(t, dir, kept...)
	create(t, dir, foreign...)
	create(t, dir, manual...)
	create(t, dir, drills...)
	create(t, dir, removed...)
	// Каталог с именем replica-drill-*.db* не должен ломать drop-drills под set -e.
	drillDir := "replica-drill-20261103T000000Z.db.dir"
	if err := os.Mkdir(filepath.Join(dir, drillDir), 0o700); err != nil {
		t.Fatal(err)
	}

	keep := []string{filepath.Join(dir, "20261015T100000Z-dddddddddddd.db"), "/elsewhere/20261020T100000Z-eeeeeeeeeeee.db", ""}
	if got, want := prune(t, dir, "keep-drills", keep...), `{"ok":true,"backups":18,"removed":4,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("first run: %s, want %s", got, want)
	}
	want := slices.Concat(kept, foreign, manual, drills, []string{drillDir})
	slices.Sort(want)
	got := listDir(t, dir)
	if !slices.Equal(got, want) {
		t.Fatalf("after first run:\n got %q\nwant %q", got, want)
	}
	if !slices.Contains(got, "20260920T100000Z-bbbbbbbbbbbb.db") {
		t.Fatal("manual September backup displaced release month-last 20260920T100000Z-bbbbbbbbbbbb.db")
	}

	// Повтор ничего не трогает: последние копии месяцев, названные и ручные остаются навсегда.
	if got, want := prune(t, dir, "keep-drills", keep...), `{"ok":true,"backups":14,"removed":0,"drillFilesRemoved":0}`; got != want {
		t.Fatalf("second run: %s, want %s", got, want)
	}
	if got, want := prune(t, dir, "drop-drills", keep...), `{"ok":true,"backups":14,"removed":0,"drillFilesRemoved":3}`; got != want {
		t.Fatalf("drop-drills run: %s, want %s", got, want)
	}
	want = slices.Concat(kept, foreign, manual, []string{drillDir})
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
	few := []string{
		"20261101T000000Z-aaaaaaaaaaaa.db",
		"20261101T000001Z-bbbbbbbbbbbb.db",
		"20261101T000002Z-cccccccccccc.db",
		"20261101T000002Z-cccccccccccc.db-wal",
	}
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

// prune_backups просит drop-drills только при удержанном общем flock и никогда не передаёт/не оставляет fd 8.
func TestPruneBackupsDrillsOnlyUnderHeldLock(t *testing.T) {
	repo, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	linkTools := func(t *testing.T, dir string, names ...string) {
		t.Helper()
		for _, name := range names {
			target, err := exec.LookPath(name)
			if err != nil {
				t.Fatalf("LookPath(%q): %v", name, err)
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	runPrune := func(t *testing.T, tmp, pathEnv string) string {
		t.Helper()
		script := `set -euo pipefail
set -E
trap 'echo "ERR trap fired" >&2; exit 99' ERR
exec 8>&-
repo=$1 tmp=$2
source "$repo/deploy/common.sh"
runtime_directory() { printf '%s\n' "$tmp"; }
replica_drill_running() { return 1; }
dc() {
  printf '%s\n' "$8" >"$tmp/drills"
  if { true >&8; } 2>/dev/null; then echo open >"$tmp/fd8-in-dc"; fi
}
prune_backups
if { true >&8; } 2>/dev/null; then echo open >"$tmp/fd8-after"; fi`
		cmd := exec.Command(bashBin, "-c", script, "bash", repo, tmp)
		if pathEnv != "" {
			cmd.Env = append(os.Environ(), "PATH="+pathEnv)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("prune_backups harness failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(tmp, "fd8-in-dc")); err == nil {
			t.Fatal("fd 8 leaked into dc exec")
		}
		if _, err := os.Stat(filepath.Join(tmp, "fd8-after")); err == nil {
			t.Fatal("fd 8 stayed open after prune_backups")
		}
		got, err := os.ReadFile(filepath.Join(tmp, "drills"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(got))
	}

	t.Run("no flock keeps drills", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.Mkdir(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkTools(t, binDir, "dirname", "mkdir")
		if got := runPrune(t, tmp, binDir); got != "keep-drills" {
			t.Fatalf("without flock: drills = %q, want keep-drills", got)
		}
	})

	t.Run("stub flock busy keeps drills and closes fd 8", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.Mkdir(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkTools(t, binDir, "dirname", "mkdir")
		if err := os.WriteFile(filepath.Join(binDir, "flock"), []byte("#!/bin/sh\n{ : >&8; } 2>/dev/null || exit 66\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := runPrune(t, tmp, binDir); got != "keep-drills" {
			t.Fatalf("with busy stub flock: drills = %q, want keep-drills", got)
		}
	})

	t.Run("stub flock free drops drills and closes fd 8", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.Mkdir(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkTools(t, binDir, "dirname", "mkdir")
		if err := os.WriteFile(filepath.Join(binDir, "flock"), []byte("#!/bin/sh\n{ : >&8; } 2>/dev/null || exit 66\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := runPrune(t, tmp, binDir); got != "drop-drills" {
			t.Fatalf("with free stub flock: drills = %q, want drop-drills", got)
		}
	})

	t.Run("unopenable lock path keeps drills under set -eE", func(t *testing.T) {
		tmp := t.TempDir()
		binDir := filepath.Join(tmp, "bin")
		if err := os.Mkdir(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		linkTools(t, binDir, "dirname", "mkdir")
		if err := os.WriteFile(filepath.Join(binDir, "flock"), []byte("#!/bin/sh\n{ : >&8; } 2>/dev/null || exit 66\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		// Каталог на месте lock-файла заставляет exec 8>"$lock_file" вернуть ошибку (EISDIR).
		if err := os.Mkdir(filepath.Join(tmp, "replica-drill.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := runPrune(t, tmp, binDir); got != "keep-drills" {
			t.Fatalf("with unopenable lock path: drills = %q, want keep-drills", got)
		}
	})

	t.Run("real flock busy and free", func(t *testing.T) {
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("no flock")
		}
		tmp := t.TempDir()
		lockPath := filepath.Join(tmp, "replica-drill.lock")
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			t.Fatal(err)
		}
		gotBusy := runPrune(t, tmp, "")
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		if gotBusy != "keep-drills" {
			t.Fatalf("with busy real flock: drills = %q, want keep-drills", gotBusy)
		}
		if gotFree := runPrune(t, tmp, ""); gotFree != "drop-drills" {
			t.Fatalf("with free real flock: drills = %q, want drop-drills", gotFree)
		}
	})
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
