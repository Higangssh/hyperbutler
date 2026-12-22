package task

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
)

const (
	// MaxArgs and MaxEnv are what the guest takes less what the wrapper adds.
	MaxArgs = ctl.MaxArgs - 4
	MaxEnv  = ctl.MaxEnv - 6

	// Took is the wrapper's first byte. It says that the session took the command, and is not
	// output.
	Took = '.'

	termCols, termRows = 200, 50
	keyName            = "HYPERBUTLER_TASK"
)

// The stop script's exit codes. Any other says that it could not run or look. They are no
// code that a shell gives by itself.
const (
	StopNone  = 10 // no process of the task was left
	StopEnded = 11 // it ended all it found
	StopLeft  = 12 // some process is still there after KILL
)

// wrapper runs the command so that a question fails instead of waiting for nobody: with an
// empty standard input, and in a session of its own, where /dev/tty does not open.
const wrapper = `stty -opost -echo 2>/dev/null; printf .; setsid -w -- "$@" </dev/null; exit $?`

// stopScript ends the processes that have HYPERBUTLER_TASK=$1 in their environment, and
// everything in their sessions: TERM once each, KILL after 5 s, and it gives up after 10 s.
// It looks again until it finds nothing twice in a row, so a process that forks meanwhile is
// found too. A session once found stays on the list: its last process may have cleared its
// environment.
//
// It knows the value from its argument, so it does not find itself, and it leaves its own
// session and its parent's (sbxd's) alone whatever it finds in them. A process's name can hold
// anything, a newline too, so the fields of its stat count from the last parenthesis. A zombie
// cannot be ended and does not count. grep's code 2 only says that some environment is not
// ours to read.
const stopScript = `exec 2>/dev/null
now() {
	read -r n l </proc/uptime || exit 1
	n=${n%.*}${n#*.}
}
sid() {
	s= t=
	while IFS= read -r l || [ -n "$l" ]; do t="$t $l"; done <"/proc/$1/stat"
	set -- ${t##*\)}
	case $1 in ''|[ZXx]) ;; *) s=$4 ;; esac
}
now; start=$n
sid $$; not=" 0 $s "
sid $PPID; not="$not$s "
sids=' ' sent=' ' found=10 none=
while :; do
	g=$(LC_ALL=C grep -lsF -- "HYPERBUTLER_TASK=$1" /proc/[0-9]*/environ)
	[ $? -lt 126 ] || exit 1
	for d in $g; do
		d=${d#/proc/}
		sid "${d%/environ}"
		[ -n "$s" ] || continue
		case $not$sids in *" $s "*) ;; *) sids="$sids$s " ;; esac
	done
	p=
	[ "$sids" = ' ' ] || for d in /proc/[0-9]*; do
		d=${d#/proc/}
		sid "$d"
		[ -n "$s" ] || continue
		case $sids in *" $s "*) p="$p $d" ;; esac
	done
	if [ -z "$p" ]; then
		[ -z "$none" ] || exit $found
		none=1
		continue
	fi
	none= found=11
	now
	if [ $((n - start)) -ge 1000 ]; then
		exit 12
	elif [ $((n - start)) -ge 500 ]; then
		kill -KILL $p
	else
		for d in $p; do
			case $sent in *" $d "*) ;; *) sent="$sent$d "; kill -TERM "$d" ;; esac
		done
	fi
	sleep 0.2 || sleep 1
done`

// Request builds the request that starts task n. env has the user's variables as NAME=value;
// they can replace the defaults for programs that nobody watches, but not the last one. key is
// that one's value, which StopRequest needs. No error holds an argument or a value.
func Request(n int, command, env []string) (req ctl.TermRequest, key string, err error) {
	if len(command) == 0 {
		return req, "", errors.New("a task needs a command")
	}
	if len(command) > MaxArgs {
		return req, "", fmt.Errorf("the command has %d arguments; a task takes at most %d", len(command), MaxArgs)
	}
	if len(env) > MaxEnv {
		return req, "", fmt.Errorf("%d variables; a task takes at most %d", len(env), MaxEnv)
	}
	for i, a := range command {
		if !sendable(a) {
			return req, "", fmt.Errorf("argument %d of the command is not text (UTF-8 without a zero byte)", i+1)
		}
	}
	for i, e := range env {
		name, value, ok := strings.Cut(e, "=")
		if !ok {
			return req, "", fmt.Errorf("variable %d has no value", i+1)
		}
		if err := checkEnvName(name); err != nil {
			return req, "", fmt.Errorf("variable %d: %w", i+1, err)
		}
		if !sendable(value) {
			return req, "", fmt.Errorf("the value of variable %d is not text (UTF-8 without a zero byte)", i+1)
		}
	}
	key = rand.Text()
	req = ctl.TermRequest{
		ID:   fmt.Sprintf("task-%d", n),
		Argv: append([]string{"/bin/sh", "-c", wrapper, "hyperbutler-task"}, command...),
		Env:  []string{"TERM=dumb", "NO_COLOR=1", "PAGER=cat", "GIT_PAGER=cat", "GIT_TERMINAL_PROMPT=0"},
		Cols: termCols, Rows: termRows,
	}
	// The guest's exec takes the last of two variables with one name.
	req.Env = append(append(req.Env, env...), keyName+"="+key)
	j, err := json.Marshal(req)
	if err != nil {
		return ctl.TermRequest{}, "", err
	}
	if len(j) > ctl.MaxData {
		return ctl.TermRequest{}, "", fmt.Errorf("the command and its variables take %d bytes to send, more than %d; put a long prompt in a file", len(j), ctl.MaxData)
	}
	return req, key, nil
}

func sendable(s string) bool { return utf8.ValidString(s) && !strings.Contains(s, "\x00") }

// EnvNames returns the names of env's variables, for the Record.
func EnvNames(env []string) []string {
	out := make([]string, len(env))
	for i, e := range env {
		out[i], _, _ = strings.Cut(e, "=")
	}
	return out
}

// StopRequest builds the request that ends the processes of task n, whose Request returned
// key. Its exit code is StopNone, StopEnded or StopLeft.
func StopRequest(n int, key string) ctl.TermRequest {
	return ctl.TermRequest{
		ID:   fmt.Sprintf("stop-%d", n),
		Argv: []string{"/bin/sh", "-c", stopScript, "hyperbutler-stop", key},
		Cols: termCols, Rows: termRows,
	}
}
