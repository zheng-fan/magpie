package sessions

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A Codex run inside a WSL distro writes Linux paths (/home/me/.codex/...) into
// state_5.sqlite while magpie on the host opens the distro's folder from
// outside. Busy checks, paginated retagging, in-place relabelling and recent
// thread moves resolve rollout_path inside the distro's root rather than
// against the host's root.
func TestWSLCodexDistroRolloutPathsMoveAndGuardActive(t *testing.T) {
	home, _ := wslDistro(t)
	codex := filepath.Join(home, ".codex")
	rel := filepath.Join("sessions", "2026", "09", "20", "rollout-2026-09-20T15-48-28-"+mgCX+".jsonl")
	main := filepath.Join(codex, rel)
	linuxMain := "/home/me/.codex/" + filepath.ToSlash(rel)

	b, err := os.ReadFile(main)
	if err != nil {
		t.Fatal(err)
	}
	orig := bytes.Replace(b, []byte(`"model_provider":"openai"`), []byte(`"model_provider":"mimo"`), 1)
	if err := os.WriteFile(main, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codex, "config.toml"), []byte("model = \"gpt-6\"\nmodel_provider = \"magpie\"\n\n[model_providers.magpie]\nname = \"magpie\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(codex, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	old := now.Add(-24 * time.Hour).Truncate(time.Second)
	_ = filepath.WalkDir(filepath.Join(codex, "sessions"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			_ = os.Chtimes(p, old, old)
		}
		return nil
	})
	if _, err := db.Exec(`CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		rollout_path TEXT NOT NULL,
		model_provider TEXT NOT NULL,
		history_mode TEXT NOT NULL DEFAULT 'legacy',
		updated_at INTEGER NOT NULL DEFAULT 0
	);
	INSERT INTO threads (id, rollout_path, model_provider, history_mode, updated_at)
	VALUES (?, ?, 'mimo', 'paginated', ?)`, mgCX, linuxMain, now.Unix()); err != nil {
		t.Fatal(err)
	}

	rowProvider := func() string {
		t.Helper()
		var p string
		if err := db.QueryRow(`SELECT model_provider FROM threads WHERE id = ?`, mgCX).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Written moments ago: busy check sees the hot file through the Linux
	// rollout_path, and RetagPagedCodexThreads leaves it alone.
	if err := os.Chtimes(main, now, now); err != nil {
		t.Fatal(err)
	}
	if !CodexThreadsBusyOn(codex, "mimo") {
		t.Fatal("CodexThreadsBusyOn missed a hot WSL rollout recorded by its Linux path")
	}
	if moved, err := RetagPagedCodexThreads(codex, "mimo", "magpie"); err != nil || len(moved) != 0 || rowProvider() != "mimo" {
		t.Fatalf("RetagPagedCodexThreads moved a hot WSL thread: moved=%v err=%v provider=%q", moved, err, rowProvider())
	}

	// Once idle past ActiveWindow, paginated retag, MoveRecentCodexThreads and
	// RelabelCodexThreads all find the rollout through its Linux rollout_path.
	if err := os.Chtimes(main, old, old); err != nil {
		t.Fatal(err)
	}
	if CodexThreadsBusyOn(codex, "mimo") {
		t.Fatal("CodexThreadsBusyOn reported an idle WSL rollout as busy")
	}
	if moved, err := RetagPagedCodexThreads(codex, "mimo", "magpie"); err != nil || len(moved) != 1 || moved[0] != mgCX || rowProvider() != "magpie" {
		t.Fatalf("RetagPagedCodexThreads on idle WSL thread: moved=%v err=%v provider=%q", moved, err, rowProvider())
	}

	if _, err := db.Exec(`UPDATE threads SET model_provider = 'mimo', history_mode = 'legacy' WHERE id = ?`, mgCX); err != nil {
		t.Fatal(err)
	}
	forgetPaged()
	movedRecent, more, err := MoveRecentCodexThreads(codex, "mimo", "magpie", time.Time{}, 64<<20)
	if err != nil || more || len(movedRecent) != 1 || movedRecent[0].ID != mgCX {
		t.Fatalf("MoveRecentCodexThreads: moved=%+v more=%v err=%v", movedRecent, more, err)
	}
	if got := codexMetaProvider(main); got != "magpie" || rowProvider() != "magpie" {
		t.Fatalf("after MoveRecentCodexThreads: file=%q row=%q", got, rowProvider())
	}

	relabelled, err := RelabelCodexThreads(codex, "magpie", "openai")
	if err != nil || len(relabelled) != 1 || relabelled[0] != mgCX {
		t.Fatalf("RelabelCodexThreads: moved=%v err=%v", relabelled, err)
	}
	if got := codexMetaProvider(main); got != "openai" || rowProvider() != "openai" {
		t.Fatalf("after RelabelCodexThreads: file=%q row=%q", got, rowProvider())
	}
}
