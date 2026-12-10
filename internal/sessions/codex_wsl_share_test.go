package sessions

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWSLShellHelper stands in for wsl.exe's POSIX sh + flock + sqlite3 helper
// inside TestMoveCodexProviderOnWSLShare and its siblings, so the WSL share
// lock and SQLite protocols run on macOS, Linux and Windows without touching a
// live WSL VM.
func TestWSLShellHelper(t *testing.T) {
	kind := os.Getenv("MAGPIE_WSL_HELPER_KIND")
	if kind == "" {
		t.Skip("run by WSL share tests")
	}
	root := os.Getenv("MAGPIE_WSL_HELPER_ROOT")
	lockedIDs := map[string]bool{}
	for _, id := range strings.Split(os.Getenv("MAGPIE_WSL_LOCKED_IDS"), ",") {
		if id = strings.TrimSpace(strings.ToLower(id)); id != "" {
			lockedIDs[id] = true
		}
	}
	toHost := func(linux string) string {
		return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(linux, "/")))
	}

	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	switch kind {
	case "hold":
		// args: [coord, target]
		target := toHost(args[1])
		id := strings.TrimSuffix(strings.ToLower(filepath.Base(target)), ".lock")
		if lockedIDs[id] {
			os.Exit(wslBusyExitCode)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("HELD\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = os.Remove(target)
		os.Exit(0)

	case "take":
		// args: [coord, target]
		target := toHost(args[1])
		id := strings.TrimSuffix(strings.ToLower(filepath.Base(target)), ".lock")
		if lockedIDs[id] {
			os.Exit(wslBusyExitCode)
		}
		os.Stdout.WriteString("HELD\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)

	case "locked":
		// args: [coord, locksDir, ids...]
		for _, id := range args[2:] {
			if lockedIDs[strings.ToLower(id)] {
				os.Stdout.WriteString(id + "\n")
			}
		}
		os.Exit(0)

	case "sqlite-stage":
		if os.Getenv("MAGPIE_WSL_DB_OPEN") == "1" {
			os.Exit(wslBusyExitCode)
		}
		lockFile := toHost(args[1])
		_ = os.WriteFile(lockFile, nil, 0o600)
		os.Stdout.WriteString("STAGE\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = os.Remove(lockFile)
		os.Exit(0)

	case "sqlite-cli":
		dbFile := toHost(args[0])
		os.Stdout.WriteString("SQLITE3\n")
		sqlBytes, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("sqlite", sqliteURL(dbFile, "_pragma=busy_timeout(5000)"))
		if err != nil {
			os.Stderr.WriteString(err.Error())
			os.Exit(1)
		}
		defer db.Close()
		sc := bufio.NewScanner(bytes.NewReader(sqlBytes))
		var tx *sql.Tx
		for sc.Scan() {
			stmt := strings.TrimSpace(sc.Text())
			if stmt == "" || strings.HasPrefix(stmt, ".") {
				continue
			}
			stmt = strings.TrimSuffix(stmt, ";")
			switch {
			case stmt == "BEGIN IMMEDIATE":
				tx, err = db.Begin()
				if err != nil {
					os.Stderr.WriteString(err.Error())
					os.Exit(1)
				}
			case stmt == "COMMIT":
				if err := tx.Commit(); err != nil {
					os.Stderr.WriteString(err.Error())
					os.Exit(1)
				}
				tx = nil
			case strings.HasPrefix(stmt, "SELECT 'COMMITTED'"):
				os.Stdout.WriteString("COMMITTED\n")
			case strings.HasPrefix(stmt, "SELECT 'ROW:'"):
				rows, err := tx.Query(stmt)
				if err != nil {
					os.Stderr.WriteString(err.Error())
					os.Exit(1)
				}
				for rows.Next() {
					var s string
					if rows.Scan(&s) == nil {
						os.Stdout.WriteString(s + "\n")
					}
				}
				rows.Close()
			case strings.HasPrefix(stmt, "UPDATE "):
				if _, err := tx.Exec(stmt); err != nil {
					os.Stderr.WriteString(err.Error())
					os.Exit(1)
				}
			}
		}
		os.Exit(0)
	}
}

type fakeWSLShareEnv struct {
	distroRoot string
	home       string
	codex      string
	lockedIDs  map[string]bool
	sqliteMode string // "sqlite-cli" or "sqlite-stage"
	dbOpen     bool
}

func setupFakeWSLShare(t *testing.T, sqliteMode string) *fakeWSLShareEnv {
	t.Helper()
	home, _ := wslDistro(t)
	distroRoot := filepath.Dir(filepath.Dir(home))
	env := &fakeWSLShareEnv{
		distroRoot: distroRoot,
		home:       home,
		codex:      filepath.Join(home, ".codex"),
		lockedIDs:  map[string]bool{},
		sqliteMode: sqliteMode,
	}

	prevShare := wslShareOf
	wslShareOf = func(p string) (distro, root, linux string, ok bool) {
		if d, r, l, ok := splitWSLShare(p); ok {
			return d, r, l, true
		}
		if under(p, distroRoot) {
			rel, err := filepath.Rel(distroRoot, p)
			if err != nil {
				return "", "", "", false
			}
			linuxPath := "/"
			if rel != "." {
				linuxPath = path.Clean("/" + filepath.ToSlash(rel))
			}
			return "Ubuntu", distroRoot, linuxPath, true
		}
		return "", "", "", false
	}

	prevCmd := wslShellCmd
	wslShellCmd = func(ctx context.Context, distro, script string, args ...string) *exec.Cmd {
		kind := ""
		switch {
		case strings.Contains(script, `rm -f -- "$2"`) && strings.Contains(script, `printf 'HELD\n'`):
			kind = "hold"
		case strings.Contains(script, `if [ -e "$2" ]; then`):
			kind = "take"
		case strings.Contains(script, `for id in "$@"`):
			kind = "locked"
		case strings.Contains(script, `command -v sqlite3`):
			kind = env.sqliteMode
		default:
			t.Fatalf("unrecognized WSL script:\n%s", script)
		}
		var locked []string
		for id, on := range env.lockedIDs {
			if on {
				locked = append(locked, id)
			}
		}
		dbOpen := "0"
		if env.dbOpen {
			dbOpen = "1"
		}
		cmdArgs := append([]string{"-test.run=^TestWSLShellHelper$", "-test.count=1", "--"}, args...)
		cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
		cmd.Env = append(os.Environ(),
			"MAGPIE_WSL_HELPER_KIND="+kind,
			"MAGPIE_WSL_HELPER_ROOT="+distroRoot,
			"MAGPIE_WSL_LOCKED_IDS="+strings.Join(locked, ","),
			"MAGPIE_WSL_DB_OPEN="+dbOpen,
		)
		return cmd
	}

	t.Cleanup(func() {
		wslShareOf = prevShare
		wslShellCmd = prevCmd
	})
	return env
}

func TestSplitWSLShare(t *testing.T) {
	cases := []struct {
		in     string
		ok     bool
		distro string
		root   string
		linux  string
	}{
		{`\\wsl.localhost\Debian\home\fz\.codex\state_5.sqlite`, true, "Debian", `\\wsl.localhost\Debian`, "/home/fz/.codex/state_5.sqlite"},
		{`\\WSL.LOCALHOST\Ubuntu-24.04\home\me\x.db`, true, "Ubuntu-24.04", `\\WSL.LOCALHOST\Ubuntu-24.04`, "/home/me/x.db"},
		{`\\wsl$\Ubuntu\home\me`, true, "Ubuntu", `\\wsl$\Ubuntu`, "/home/me"},
		{`//wsl.localhost/Ubuntu/home/me/x.db`, true, "Ubuntu", `//wsl.localhost/Ubuntu`, "/home/me/x.db"},
		{`\\wsl.localhost\-bad\home\me`, false, "", "", ""},
		{`\\wsl.localhost\..\home\me`, false, "", "", ""},
		{`\\server\wsl.localhost\x.db`, false, "", "", ""},
		{`C:\Users\fz\.codex\state_5.sqlite`, false, "", "", ""},
	}
	for _, tc := range cases {
		distro, root, linux, ok := splitWSLShare(tc.in)
		if ok != tc.ok || distro != tc.distro || root != tc.root || linux != tc.linux {
			t.Errorf("splitWSLShare(%q) = (%q, %q, %q, %v), want (%q, %q, %q, %v)",
				tc.in, distro, root, linux, ok, tc.distro, tc.root, tc.linux, tc.ok)
		}
	}
	got := codexRolloutIn(`\\wsl.localhost\Debian\home\fz\.codex`, "/home/fz/.codex/sessions/2026/05/02/rollout.jsonl")
	want := `\\wsl.localhost\Debian\home\fz\.codex\sessions\2026\05\02\rollout.jsonl`
	if got != want {
		t.Errorf("codexRolloutIn = %q, want %q", got, want)
	}
}

// On Windows, migrating a WSL Codex session over \\wsl.localhost hit
// ERROR_INVALID_FUNCTION on LockFileEx (reported as ErrActive / "still
// writing") and SQLITE_BUSY on WAL state_5.sqlite. Both the distro sqlite3
// path and the staged WAL checkpoint fallback move idle sessions, refuse
// sessions held by a WSL Codex, and keep files and database consistent.
func TestMoveCodexProviderOnWSLShare(t *testing.T) {
	for _, mode := range []string{"sqlite-cli", "sqlite-stage"} {
		t.Run(mode, func(t *testing.T) {
			env := setupFakeWSLShare(t, mode)
			locks := filepath.Join(env.codex, "thread-writer-locks")
			if err := os.MkdirAll(locks, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(locks, ".coordination.lock"), nil, 0o644); err != nil {
				t.Fatal(err)
			}

			rel := filepath.Join("sessions", "2026", "09", "20", "rollout-2026-09-20T15-48-28-"+mgCX+".jsonl")
			main := filepath.Join(env.codex, rel)
			b, err := os.ReadFile(main)
			if err != nil {
				t.Fatal(err)
			}
			orig := bytes.Replace(b, []byte(`"model_provider":"openai"`), []byte(`"model_provider":"mimo"`), 1)
			old := time.Now().Add(-30 * 24 * time.Hour).Truncate(time.Second)
			if err := os.WriteFile(main, orig, 0o644); err != nil {
				t.Fatal(err)
			}
			_ = filepath.WalkDir(filepath.Join(env.codex, "sessions"), func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					_ = os.Chtimes(p, old, old)
				}
				return nil
			})
			if err := os.WriteFile(filepath.Join(env.codex, "config.toml"), []byte("model = \"gpt-6\"\nmodel_provider = \"magpie\"\n\n[model_providers.magpie]\nname = \"magpie\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			// Create a WAL state_5.sqlite whose rows still live in state_5.sqlite-wal
			// (as Codex leaves it on disk when no clean checkpoint ran on exit).
			dbPath := filepath.Join(env.codex, "state_5.sqlite")
			setupDB, err := sql.Open("sqlite", sqliteURL(dbPath, "_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := setupDB.Exec(`CREATE TABLE threads (
				id TEXT PRIMARY KEY,
				rollout_path TEXT NOT NULL,
				model_provider TEXT NOT NULL,
				title TEXT NOT NULL,
				archived INTEGER NOT NULL DEFAULT 0
			);
			INSERT INTO threads VALUES (?, ?, 'mimo', 'blog theme', 0)`,
				mgCX, "/home/me/.codex/"+filepath.ToSlash(rel)); err != nil {
				setupDB.Close()
				t.Fatal(err)
			}
			rawDB, err := os.ReadFile(dbPath)
			if err != nil {
				setupDB.Close()
				t.Fatal(err)
			}
			rawWAL, err := os.ReadFile(dbPath + "-wal")
			if err != nil || len(rawWAL) == 0 {
				setupDB.Close()
				t.Fatalf("expected non-empty WAL file, err=%v len=%d", err, len(rawWAL))
			}
			setupDB.Close()
			if err := os.WriteFile(dbPath, rawDB, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dbPath+"-wal", rawWAL, 0o644); err != nil {
				t.Fatal(err)
			}

			// 1. Thread held open in WSL: refused with ErrActive, nothing changed.
			env.lockedIDs[strings.ToLower(mgCX)] = true
			if _, err := MoveCodexProvider(mgCX, "magpie"); !errors.Is(err, ErrActive) {
				t.Fatalf("held thread: err=%v, want ErrActive", err)
			}
			if got, _ := os.ReadFile(main); !bytes.Equal(got, orig) {
				t.Fatal("held thread file was modified")
			}

			// 2. In stage mode, if state_5.sqlite is open in WSL while sqlite3 CLI
			// is unavailable, files are put back untouched and ErrActive is returned.
			env.lockedIDs[strings.ToLower(mgCX)] = false
			if mode == "sqlite-stage" {
				env.dbOpen = true
				if _, err := MoveCodexProvider(mgCX, "magpie"); !errors.Is(err, ErrActive) {
					t.Fatalf("open WAL db in stage mode: err=%v, want ErrActive", err)
				}
				if got, _ := os.ReadFile(main); !bytes.Equal(got, orig) {
					t.Fatal("file stayed rewritten after stage mode refused an open WAL db")
				}
				if kept := providerTrash(t); len(kept) != 0 {
					t.Fatalf("trash backup left after rollback: %v", kept)
				}
				env.dbOpen = false
			}

			// 3. Idle WSL thread moves cleanly: both file and state_5.sqlite row update.
			mv, err := MoveCodexProvider(mgCX, "magpie")
			if err != nil {
				t.Fatalf("MoveCodexProvider: %v", err)
			}
			if mv.From != "mimo" || mv.To != "magpie" || len(mv.Files) != 1 || len(mv.DB) != 1 {
				t.Fatalf("unexpected move: %+v", mv)
			}
			if got := codexMetaProvider(main); got != "magpie" {
				t.Fatalf("file provider = %q, want magpie", got)
			}
			if prov, title, arch := threadProvider(t, dbPath, mgCX); prov != "magpie" || title != "blog theme" || arch != 0 {
				t.Fatalf("db row = (%q, %q, %d), want (magpie, blog theme, 0)", prov, title, arch)
			}
			lockFile := filepath.Join(locks, strings.ToLower(mgCX)+".lock")
			if _, err := os.Stat(lockFile); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("lock file left behind: %v", err)
			}
		})
	}
}

// PortCodexRollouts and RetagLoadedCodexThreads coordinate through WSL flock
// on a WSL share as well.
func TestPortAndRetagLoadedCodexOnWSLShare(t *testing.T) {
	env := setupFakeWSLShare(t, "sqlite-cli")
	locks := filepath.Join(env.codex, "thread-writer-locks")
	if err := os.MkdirAll(locks, 0o755); err != nil {
		t.Fatal(err)
	}

	// Put a compacted rollout in the WSL Codex home.
	lines := portRolloutLines("Progress: WSL lock fixed.")
	dayDir := filepath.Join(env.codex, "sessions", "2026", "10", "20")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(dayDir, "rollout-2026-10-20T15-05-20-"+portThread+".jsonl")
	if err := os.WriteFile(rollout, []byte(strings.Join(lines, "\n")+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(rollout, old, old); err != nil {
		t.Fatal(err)
	}

	// Held in WSL: PortCodexRollouts leaves it in Held.
	env.lockedIDs[strings.ToLower(portThread)] = true
	res, err := PortCodexRollouts(context.Background(), env.codex)
	if err != nil || len(res.Held) != 1 || len(res.Rewritten) != 0 {
		t.Fatalf("PortCodexRollouts while held: %+v, %v", res, err)
	}

	// RetagLoadedCodexThreads moves the locked thread while its lock file exists.
	lockPath := filepath.Join(locks, strings.ToLower(portThread)+".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(env.codex, "state_5.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	linuxRollout := "/home/me/.codex/sessions/2026/10/20/" + filepath.Base(rollout)
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL, model_provider TEXT NOT NULL, history_mode TEXT NOT NULL DEFAULT 'legacy');
		INSERT INTO threads VALUES (?, ?, 'openai', 'legacy')`, portThread, linuxRollout); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()

	moved, err := RetagLoadedCodexThreads(env.codex, "openai", "magpie")
	if err != nil || len(moved) != 1 || moved[0] != portThread {
		t.Fatalf("RetagLoadedCodexThreads: moved=%v err=%v", moved, err)
	}
	if got := codexMetaProvider(rollout); got != "magpie" {
		t.Fatalf("retagged rollout provider = %q, want magpie", got)
	}

	// Once released in WSL, PortCodexRollouts rewrites the compaction item.
	env.lockedIDs[strings.ToLower(portThread)] = false
	res, err = PortCodexRollouts(context.Background(), env.codex)
	if err != nil || !res.Done || len(res.Rewritten) != 1 || len(res.Held) != 0 {
		t.Fatalf("PortCodexRollouts after release: %+v, %v", res, err)
	}
}
