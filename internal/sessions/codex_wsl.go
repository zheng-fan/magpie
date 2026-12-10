package sessions

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/steady"
)

// Codex in WSL keeps its rollouts, thread-writer-locks and state_<n>.sqlite in
// the distro's ~/.codex, which magpie on Windows reaches over Plan 9
// (\\wsl.localhost\<distro>\... or \\wsl$\<distro>\...). Plan 9 rejects Windows
// byte-range locks (LockFileEx answers ERROR_INVALID_FUNCTION), and a Codex
// running inside the distro takes Linux flock locks in the WSL kernel and
// writes Linux paths (/home/me/.codex/...) into state_<n>.sqlite. So on a WSL
// share thread locks are taken and probed in the distro through wsl.exe with
// flock, state_<n>.sqlite reads go through OpenUntouched, and state_<n>.sqlite
// writes run through the distro's sqlite3 when installed, or through a
// checkpointed temporary copy while no process in the distro holds the
// database open.

// wslShareOf splits a path on Windows' WSL share into its distro, the share
// root magpie opens its / through, and the Linux path inside the distro; a
// test stands in for it to put a temporary folder behind a fake share.
var wslShareOf = splitWSLShare

func splitWSLShare(p string) (distro, root, linux string, ok bool) {
	if strings.IndexByte(p, 0) >= 0 {
		return "", "", "", false
	}
	s := strings.ReplaceAll(p, `\`, "/")
	low := strings.ToLower(s)
	prefixLen := 0
	switch {
	case strings.HasPrefix(low, "//wsl.localhost/"):
		prefixLen = len("//wsl.localhost/")
	case strings.HasPrefix(low, "//wsl$/"):
		prefixLen = len("//wsl$/")
	default:
		return "", "", "", false
	}
	rest := s[prefixLen:]
	tail := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		distro, tail = rest[:i], rest[i+1:]
	} else {
		distro = rest
	}
	if distro == "" || distro == "." || distro == ".." || strings.HasPrefix(distro, "-") {
		return "", "", "", false
	}
	return distro, p[:prefixLen+len(distro)], path.Clean("/" + tail), true
}

// codexIsAbs reports whether p is an absolute path on this system or on a WSL
// share.
func codexIsAbs(p string) bool {
	return filepath.IsAbs(p) || onWSLShare(p)
}

// codexRolloutIn resolves a rollout_path from a Codex state database inside
// home. A Codex run in WSL records the distro's Linux path (/home/me/.codex/...)
// in state_<n>.sqlite while Windows opens home through the distro's root.
func codexRolloutIn(home, raw string) string {
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		clean := path.Clean(raw)
		if _, root, _, ok := wslShareOf(home); ok {
			return joinWSLRoot(root, clean)
		}
		if root, ok := wslListedRoot(home); ok && !under(filepath.Clean(raw), filepath.Clean(home)) {
			return filepath.Join(root, filepath.FromSlash(clean))
		}
	}
	return filepath.Clean(raw)
}

func joinWSLRoot(root, linuxClean string) string {
	if strings.HasPrefix(root, `\\`) {
		if linuxClean == "/" {
			return root + `\`
		}
		return root + strings.ReplaceAll(linuxClean, "/", `\`)
	}
	if filepath.Separator == '\\' && !strings.HasPrefix(root, "//") {
		return filepath.Join(root, filepath.FromSlash(linuxClean))
	}
	if linuxClean == "/" {
		return strings.TrimRight(root, "/") + "/"
	}
	return strings.TrimRight(root, "/") + linuxClean
}

// wslListedRoot is the local root folder standing for / of the WSL distro that
// holds codexHome, when WSLHomes names a local folder (as wslDistro does in
// tests).
func wslListedRoot(codexHome string) (string, bool) {
	rootOf := func(h string) (string, bool) {
		if h == "" || onWSLShare(h) || !under(codexHome, h) {
			return "", false
		}
		if strings.EqualFold(filepath.Base(filepath.Dir(h)), "home") {
			return filepath.Dir(filepath.Dir(h)), true
		}
		if strings.EqualFold(filepath.Base(h), "root") {
			return filepath.Dir(h), true
		}
		return "", false
	}
	wslSess.Lock()
	loaded := wslSess.loaded
	for _, l := range wslSess.lists {
		if l != nil {
			if r, ok := rootOf(l.Home); ok {
				wslSess.Unlock()
				return r, true
			}
		}
	}
	wslSess.Unlock()
	if !loaded && wslLooking() {
		for _, h := range WSLHomes() {
			if r, ok := rootOf(h.Home); ok {
				return r, true
			}
		}
	}
	return "", false
}

// wslShellCmd builds the command that runs a POSIX sh script in distro with
// args as $1, $2, ...; a test stands in for it to run the script against a
// temporary folder without wsl.exe.
var wslShellCmd = func(ctx context.Context, distro, script string, args ...string) *exec.Cmd {
	argv := append([]string{"-d", distro, "-e", "sh", "-ceu", script, "sh"}, args...)
	cmd := proc.CommandContext(ctx, "wsl.exe", argv...)
	cmd.Env = append(os.Environ(), "WSL_UTF8=1")
	return cmd
}

const (
	wslLockStartWait = 15 * time.Second
	wslLockStopWait  = 12 * time.Second
	wslBusyExitCode  = 75
)

// startWSLLock runs a lock-holding script in distro that prints "HELD" once
// its flock locks are in place and waits on stdin until letGo closes it.
// Exit code 75 means another process in the distro holds the lock.
func startWSLLock(distro, script string, args ...string) (letGo func(), held bool, err error) {
	if !wslUp(distro) {
		return nil, false, fmt.Errorf("WSL %s isn't running", distro)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := wslShellCmd(ctx, distro, script, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, false, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		cancel()
		return nil, false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, false, err
	}

	startTimer := time.AfterFunc(wslLockStartWait, cancel)
	line, rerr := bufio.NewReader(stdout).ReadString('\n')
	startTimer.Stop()

	if strings.TrimSpace(line) == "HELD" {
		var once sync.Once
		return func() {
			once.Do(func() {
				_ = stdin.Close()
				stopTimer := time.AfterFunc(wslLockStopWait, cancel)
				_ = cmd.Wait()
				stopTimer.Stop()
				cancel()
			})
		}, true, nil
	}

	_ = stdin.Close()
	stopTimer := time.AfterFunc(wslLockStopWait, cancel)
	werr := cmd.Wait()
	stopTimer.Stop()
	cancel()
	proc.WSLSaid(stderr.Bytes(), werr)

	var exitErr *exec.ExitError
	if errors.As(werr, &exitErr) && exitErr.ExitCode() == wslBusyExitCode {
		return nil, false, nil
	}
	if werr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, false, fmt.Errorf("%s: %w", msg, werr)
		}
		return nil, false, werr
	}
	if rerr != nil {
		return nil, false, rerr
	}
	return nil, false, errors.New("WSL lock helper ended before taking the lock")
}

// wslHoldCodexThread is holdCodexThread for a Codex home on a WSL share, using
// Linux flock inside the distro so it coordinates with Codex running in WSL.
func wslHoldCodexThread(distro, linuxHome, id string) (func(), error) {
	locks := path.Join(linuxHome, "thread-writer-locks")
	coord := path.Join(locks, ".coordination.lock")
	target := path.Join(locks, strings.ToLower(id)+".lock")
	const script = `
exec 9<>"$1"
flock -w 10 9 || exit 75
exec 8<>"$2"
if ! flock -n 8; then
	exit 75
fi
exec 9>&-
printf 'HELD\n'
cat >/dev/null
exec 9<>"$1"
got=0
flock -w 10 9 && got=1
flock -u 8 || true
exec 8>&-
if [ "$got" = 1 ]; then
	rm -f -- "$2"
fi
`
	letGo, held, err := startWSLLock(distro, script, coord, target)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, errThreadOpen
	}
	return letGo, nil
}

// wslTakeCodexThread is takeThread for a Codex home on a WSL share: it holds
// the home's coordination lock and, when present, the thread's lock file in
// the WSL kernel until release.
func wslTakeCodexThread(distro, linuxHome, thread string) (func(), error) {
	locks := path.Join(linuxHome, "thread-writer-locks")
	coord := path.Join(locks, ".coordination.lock")
	target := path.Join(locks, thread+".lock")
	const script = `
exec 9<>"$1"
flock -w 10 9 || exit 75
if [ -e "$2" ]; then
	exec 8<>"$2"
	if ! flock -n 8; then
		exit 75
	fi
fi
printf 'HELD\n'
cat >/dev/null
`
	letGo, held, err := startWSLLock(distro, script, coord, target)
	if err != nil || !held {
		return nil, errRolloutHeld
	}
	return letGo, nil
}

// wslCodexLockedIDs probes which of ids in thread-writer-locks are currently
// held with Linux flock inside distro.
func wslCodexLockedIDs(distro, linuxHome string, ids []string) map[string]bool {
	if len(ids) == 0 || !wslUp(distro) {
		return nil
	}
	locks := path.Join(linuxHome, "thread-writer-locks")
	coord := path.Join(locks, ".coordination.lock")
	const script = `
coord="$1"
dir="$2"
shift 2
exec 9<>"$coord"
flock -w 10 9 || exit 0
for id in "$@"; do
	p="$dir/$id.lock"
	[ -f "$p" ] || continue
	if ! (exec 8<>"$p" && flock -n 8) 2>/dev/null; then
		printf '%s\n' "$id"
	fi
done
`
	ctx, cancel := context.WithTimeout(context.Background(), wslLockStartWait)
	defer cancel()
	args := append([]string{coord, locks}, ids...)
	cmd := wslShellCmd(ctx, distro, script, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	proc.WSLSaid(stderr.Bytes(), err)
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if id := strings.TrimSpace(sc.Text()); id != "" && safeID.MatchString(id) {
			out[strings.ToLower(id)] = true
		}
	}
	return out
}

// openCodexStateRO opens a Codex state database read-only: through
// OpenUntouched when it sits on a WSL share (where an open in place of a WAL
// database fails on LockFileEx with SQLITE_BUSY), in place otherwise.
func openCodexStateRO(dbPath string) (*sql.DB, func(), error) {
	if onWSLShare(dbPath) {
		return OpenUntouched(dbPath)
	}
	db, err := sql.Open("sqlite", sqliteURL(dbPath, "mode=ro&_pragma=busy_timeout(2000)"))
	if err != nil {
		return nil, nil, err
	}
	return db, func() { db.Close() }, nil
}

func forgetUntouched(path string) {
	cursorSnaps.Lock()
	if s := cursorSnaps.m[path]; s != nil {
		delete(cursorSnaps.m, path)
		s.gone = true
		if s.users == 0 {
			s.drop()
		}
	}
	cursorSnaps.Unlock()
}

// updateCodexThreadProviders updates threads.model_provider to to for ids in
// the Codex state database at dbPath (matching model_provider = from when from
// is set, and history_mode = 'paginated' when paginatedOnly is set), and
// returns the ids whose rows matched. A database without the required columns
// is left alone.
func updateCodexThreadProviders(dbPath string, ids []string, from, to string, paginatedOnly bool) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if !codexProviderRe.MatchString(to) || (from != "" && !codexProviderRe.MatchString(from)) {
		return nil, fmt.Errorf("can't move Codex's threads from %q to %q", from, to)
	}
	valid := make([]string, 0, len(ids))
	for _, id := range ids {
		if safeID.MatchString(id) {
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return nil, nil
	}
	if distro, _, linuxDB, ok := wslShareOf(dbPath); ok {
		return wslUpdateCodexState(distro, linuxDB, dbPath, valid, from, to, paginatedOnly)
	}
	return updateLocalCodexState(dbPath, valid, from, to, paginatedOnly, false)
}

func codexStateHasColumns(db *sql.DB, paginatedOnly bool) bool {
	var n int
	if paginatedOnly {
		if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('threads') WHERE name IN ('id','model_provider','history_mode')`).Scan(&n); err != nil || n != 3 {
			return false
		}
		return true
	}
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('threads') WHERE name IN ('id','model_provider')`).Scan(&n); err != nil || n != 2 {
		return false
	}
	return true
}

func updateLocalCodexState(dbPath string, ids []string, from, to string, paginatedOnly, checkpoint bool) ([]string, error) {
	db, err := sql.Open("sqlite", sqliteURL(dbPath, "_pragma=busy_timeout(5000)"))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if !codexStateHasColumns(db, paginatedOnly) {
		return nil, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	q := `UPDATE threads SET model_provider = ? WHERE id = ?`
	if from != "" {
		q += ` AND model_provider = ?`
	}
	if paginatedOnly {
		q += ` AND history_mode = 'paginated'`
	}
	stmt, err := tx.Prepare(q)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	var done []string
	for _, id := range ids {
		var res sql.Result
		if from != "" {
			res, err = stmt.Exec(to, id, from)
		} else {
			res, err = stmt.Exec(to, id)
		}
		if err != nil {
			stmt.Close()
			_ = tx.Rollback()
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			done = append(done, id)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if checkpoint {
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	if err := db.Close(); err != nil {
		return nil, err
	}
	forgetPaged()
	return done, nil
}

func wslUpdateCodexState(distro, linuxDB, hostDB string, ids []string, from, to string, paginatedOnly bool) ([]string, error) {
	ro, closeRO, err := openCodexStateRO(hostDB)
	if err != nil {
		return nil, err
	}
	hasCols := codexStateHasColumns(ro, paginatedOnly)
	closeRO()
	if !hasCols {
		return nil, nil
	}
	if !wslUp(distro) {
		return nil, fmt.Errorf("WSL %s isn't running", distro)
	}

	const script = `
if command -v sqlite3 >/dev/null 2>&1; then
	printf 'SQLITE3\n'
	exec sqlite3 -bail "$1"
fi
exec 9<>"$2"
flock -w 5 9 || exit 75
while IFS= read -r t; do
	case "$t" in
		"$1"|"$1-wal"|"$1-shm") exit 75 ;;
	esac
done <<EOF
$(printf '%s\0' /proc/[0-9]*/fd/* | xargs -0 readlink 2>/dev/null || true)
EOF
printf 'STAGE\n'
cat >/dev/null
rm -f -- "$2"
`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := wslShellCmd(ctx, distro, script, linuxDB, linuxDB+".magpie.lock")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	br := bufio.NewReader(stdout)
	startTimer := time.AfterFunc(wslLockStartWait, cancel)
	mode, rerr := br.ReadString('\n')
	startTimer.Stop()

	switch strings.TrimSpace(mode) {
	case "SQLITE3":
		sqlText := buildWSLCodexUpdateSQL(ids, from, to, paginatedOnly)
		_, werr := io.WriteString(stdin, sqlText)
		cerr := stdin.Close()
		stopTimer := time.AfterFunc(wslLockStartWait, cancel)
		rest, outErr := io.ReadAll(br)
		waitErr := cmd.Wait()
		stopTimer.Stop()
		proc.WSLSaid(stderr.Bytes(), waitErr)
		if waitErr != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return nil, fmt.Errorf("%s: %w", msg, waitErr)
			}
			return nil, waitErr
		}
		if werr != nil {
			return nil, werr
		}
		if cerr != nil {
			return nil, cerr
		}
		if outErr != nil {
			return nil, outErr
		}
		var done []string
		committed := false
		sc := bufio.NewScanner(bytes.NewReader(rest))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "COMMITTED" {
				committed = true
			} else if id, ok := strings.CutPrefix(line, "ROW:"); ok && safeID.MatchString(id) {
				done = append(done, id)
			}
		}
		if !committed {
			return nil, errors.New("sqlite3 ended before committing")
		}
		forgetUntouched(hostDB)
		forgetPaged()
		return done, nil

	case "STAGE":
		finish := func() {
			_ = stdin.Close()
			stopTimer := time.AfterFunc(wslLockStopWait, cancel)
			_ = cmd.Wait()
			stopTimer.Stop()
		}
		defer finish()
		return stageWSLCodexState(hostDB, ids, from, to, paginatedOnly)

	default:
		_ = stdin.Close()
		stopTimer := time.AfterFunc(wslLockStopWait, cancel)
		waitErr := cmd.Wait()
		stopTimer.Stop()
		proc.WSLSaid(stderr.Bytes(), waitErr)
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == wslBusyExitCode {
			return nil, errThreadOpen
		}
		if waitErr != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return nil, fmt.Errorf("%s: %w", msg, waitErr)
			}
			return nil, waitErr
		}
		if rerr != nil {
			return nil, rerr
		}
		return nil, errors.New("WSL SQLite helper ended unexpectedly")
	}
}

func buildWSLCodexUpdateSQL(ids []string, from, to string, paginatedOnly bool) string {
	var b strings.Builder
	b.WriteString(".timeout 5000\nBEGIN IMMEDIATE;\n")
	whereTail := ""
	if from != "" {
		whereTail += " AND model_provider = '" + from + "'"
	}
	if paginatedOnly {
		whereTail += " AND history_mode = 'paginated'"
	}
	const batch = 200
	for len(ids) > 0 {
		part := ids[:min(batch, len(ids))]
		ids = ids[len(part):]
		var inList strings.Builder
		for i, id := range part {
			if i > 0 {
				inList.WriteByte(',')
			}
			inList.WriteByte('\'')
			inList.WriteString(id)
			inList.WriteByte('\'')
		}
		clause := " WHERE id IN (" + inList.String() + ")" + whereTail
		b.WriteString("SELECT 'ROW:' || id FROM threads" + clause + ";\n")
		b.WriteString("UPDATE threads SET model_provider = '" + to + "'" + clause + ";\n")
	}
	b.WriteString("COMMIT;\nSELECT 'COMMITTED';\n")
	return b.String()
}

func stageWSLCodexState(hostDB string, ids []string, from, to string, paginatedOnly bool) ([]string, error) {
	fi, err := os.Stat(hostDB)
	if err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp("", "magpie-codex-sqlite-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	localDB := filepath.Join(tmpDir, filepath.Base(hostDB))
	if err := copyFile(hostDB, localDB); err != nil {
		return nil, err
	}
	if wfi, err := os.Stat(hostDB + "-wal"); err == nil && wfi.Size() > 0 {
		if err := copyFile(hostDB+"-wal", localDB+"-wal"); err != nil {
			return nil, err
		}
	}

	done, err := updateLocalCodexState(localDB, ids, from, to, paginatedOnly, true)
	if err != nil || len(done) == 0 {
		return nil, err
	}

	in, err := os.Open(localDB)
	if err != nil {
		return nil, err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(hostDB), ".magpie-"+filepath.Base(hostDB)+"-*")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		return nil, err
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		return nil, err
	}
	if err := steady.Sync(tmp); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	_ = in.Close()
	if err := steady.Rename(tmp.Name(), hostDB); err != nil {
		return nil, err
	}
	ok = true
	_ = os.Remove(hostDB + "-wal")
	_ = os.Remove(hostDB + "-shm")
	forgetUntouched(hostDB)
	forgetPaged()
	return done, nil
}
