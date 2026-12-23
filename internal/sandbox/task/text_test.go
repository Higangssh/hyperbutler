package task

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Higangssh/hyperbutler/internal/redact"
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
)

func TestReplay(t *testing.T) {
	const full = ctl.MaxData
	long := noise(3 * full)
	line := bytes.Repeat([]byte("50% \r"), full) // output that repeats
	for _, tc := range []struct {
		name  string
		seen  []byte
		frame []byte
		skip  int
		gap   bool
	}{
		{"nothing before", nil, []byte(".abc"), 0, false},
		{"nothing new", []byte(".abc"), []byte(".abc"), 4, false},
		{"some new", []byte(".abc"), []byte(".abcabc"), 4, false},
		{"one below a full frame", long[:100], long[:full-1], 100, false},
		{"less than arrived", []byte(".abc"), []byte(".a"), 2, true},
		{"all of a full frame is new", long[:full], long[2*full:], 0, true},
		{"a full frame that overlaps", long[:2*full], long[full+100 : 2*full+100], full - 100, true},
		{"a full frame that is known", long[:2*full], long[full : 2*full], full, true},
		{"the first full frame", long[:10], long[:full], 10, true},
		{"repeating output", line[:full+5], line[:full], full, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r Replay
			for p := range slices.Chunk(tc.seen, 1000) {
				r.Add(p)
			}
			if skip, gap := r.Skip(tc.frame); skip != tc.skip || gap != tc.gap {
				t.Fatalf("skip %d, gap %v; want %d, %v", skip, gap, tc.skip, tc.gap)
			}
			if len(r.tail) > 4*full {
				t.Fatalf("keeps %d bytes", len(r.tail))
			}
		})
	}
}

// TestReplayWorstCase: a guest that chooses both sides cannot make it slow.
func TestReplayWorstCase(t *testing.T) {
	var r Replay
	r.Add(bytes.Repeat([]byte("a"), 2*ctl.MaxData))
	frame := append(bytes.Repeat([]byte("a"), ctl.MaxData-1), 'b')
	t0 := time.Now()
	if skip, _ := r.Skip(frame); skip != ctl.MaxData-1 {
		t.Fatalf("skip %d", skip)
	}
	if d := time.Since(t0); d > time.Second {
		t.Fatalf("took %v", d)
	}
}

func FuzzOverlap(f *testing.F) {
	f.Add([]byte("abcab"), []byte("abd"))
	f.Add([]byte("aaaa"), []byte("aa"))
	f.Add([]byte("xaabaa"), []byte("aabaaab"))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		want := 0
		for n := min(len(a), len(b)); n > 0; n-- {
			if bytes.Equal(a[len(a)-n:], b[:n]) {
				want = n
				break
			}
		}
		if got := overlap(a, b); got != want {
			t.Fatalf("overlap(%q, %q) = %d, want %d", a, b, got, want)
		}
	})
}

func clean(pieces ...string) string {
	var c Cleaner
	var out []byte
	for _, p := range pieces {
		out = append(out, c.Clean([]byte(p))...)
	}
	return string(append(out, c.Flush()...))
}

func TestCleaner(t *testing.T) {
	long := strings.Repeat("x", maxSequence)
	for _, tc := range []struct{ name, in, want string }{
		{"text", "héllo\t한글 👍🏽 \"C:\\x\"\n", "héllo\t한글 👍🏽 \"C:\\x\"\n"},
		{"wide and no-break spaces", "a\u3000b\u00a0c", "a\u3000b\u00a0c"},
		{"CSI", "\x1b[1;31mred\x1b[0m \x1b[?25l\x1b[2 q.", "red ."},
		{"CSI in C1", "a\u009b31mb", "ab"},
		{"OSC, ended by BEL and by ST", "\x1b]0;title\x07a\x1b]8;;http://x\x1b\\link\x1b]8;;\u009cb", "alinkb"},
		{"DCS, APC, PM, SOS", "a\x1bPq#0\nx\x1b\\b\x1b_G\x1b\\c\x1b^p\x1b\\d\x1bXs\x1b\\e", "abcde"},
		{"strings in C1", "a\u0090x\u009cb\u009dx\u009cc\u009ex\u009cd\u009fx\u009ce\u0098x\u009cf", "abcdef"},
		{"single ESC", "a\x1b7b\x1bMc\x1b(Bd\x1b#8e\x1b=f", "abcdef"},
		{"ESC ( [ is whole", "a\x1b([1mb", "a1mb"},
		{"other C1", "a\u0085\u0084b", "ab"},
		{"C1 as a raw byte", "a\x9b31m", "a\ufffd31m"},
		{"tmux passes a sequence on", "a\x1bPtmux;\x1b\x1b]0;t\x07\x1b\\b", "ab"},
		{"CAN ends a sequence", "a\x1b[31\x18b\x1b]0;t\x1ac", "abc"},
		{"ESC starts anew", "a\x1b[3\x1b[31mb\x1b\x1b[mc", "abc"},
		{"cut off by a newline", "a\x1b[31\nb\x1b\nc", "a\nb\nc"},
		{"cut off by other text", "a\x1b[31한m", "a한m"},
		{"unterminated CSI", "a\x1b[31", "a\ufffd"},
		{"ESC at the end", "a\x1b", "a\ufffd"},
		{"unterminated OSC", "a\x1b]0;" + long + "tail\n", "a\ufffdxxxtail\n"},
		{"unterminated CSI, long", "a\x1b[" + strings.Repeat("1", maxSequence) + "\n", "a\ufffd1\n"},
		{"CRLF", "a\r\nb\r\r\n", "a\nb\n"},
		{"progress", "\r 1%\r 2%\r\x1b[K 3%\n\rdone\r", " 1%\n 2%\n 3%\ndone\n"},
		{"other control characters", "a\x00b\x07c\x08d\x7fe\x0cf", "a\ufffdb\ufffdc\ufffdd\ufffde\ufffdf"},
		{"bidirectional and invisible", "a\u202eb\u2066c\u200fd\u200be\u2028f\ufeffg", "a\ufffdb\ufffdc\ufffdd\ufffde\ufffdf\ufffdg"},
		{"private use", "a\ue0b0b", "a\ufffdb"},
		{"not UTF-8", "a\xffb\xc3(\xe2\x82", "a\ufffdb\ufffd(\ufffd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := clean(tc.in); got != tc.want {
				t.Fatalf("got  %q\nwant %q", got, tc.want)
			}
			if got := clean(strings.Split(tc.in, "")...); !strings.ContainsRune(tc.in, utf8.RuneError) && utf8.ValidString(tc.in) && got != tc.want {
				t.Fatalf("by characters: got %q", got)
			}
			var pieces []string
			for i := range len(tc.in) {
				pieces = append(pieces, tc.in[i:i+1])
			}
			if got := clean(pieces...); got != tc.want {
				t.Fatalf("by bytes: got %q", got)
			}
		})
	}
}

// FuzzCleaner: only plain characters, newlines and tabs come out, and it makes no difference
// where the input was cut.
func FuzzCleaner(f *testing.F) {
	f.Add([]byte("a\x1b[31mb\x1b]0;t\x07\r\n"), uint16(3), uint16(4))
	f.Add([]byte("\u009b1m\xe2\x82\xac\x1bP\x1b\x1b[\x1b\\"), uint16(1), uint16(6))
	f.Add([]byte("1%\r2%\r\x1b"), uint16(3), uint16(0))
	f.Fuzz(func(t *testing.T, in []byte, a, b uint16) {
		got := clean(string(in))
		for _, r := range got {
			if r != '\n' && r != '\t' && !plain(r) {
				t.Fatalf("%q let %U through: %q", in, r, got)
			}
		}
		if !utf8.ValidString(got) {
			t.Fatalf("%q gave bytes that are not UTF-8: %q", in, got)
		}
		i := min(int(a), len(in))
		j := min(i+int(b), len(in))
		if cut := clean(string(in[:i]), string(in[i:j]), string(in[j:])); cut != got {
			t.Fatalf("%q cut at %d and %d:\n%q\n%q", in, i, j, cut, got)
		}
	})
}

func TestRedactCommand(t *testing.T) {
	const s = "hunter2 Secret9"
	const m = redact.Mark
	const ant = "sk-ant-" + "api03-AbCdEfGhIjKlMnOpQrStUv-_0123456789"
	const hex = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct{ in, want []string }{
		{[]string{"codex", "exec", "fix the token=abc handling and the rest"}, []string{"codex", "exec", "fix the token=" + m + " handling and the rest"}},
		{[]string{"npm", "test", "--", "-p", "80", "a=b"}, []string{"npm", "test", "--", "-p", "80", "a=b"}},
		{[]string{"x", "--api-key", s, "y"}, []string{"x", "--api-key", m, "y"}},
		{[]string{"x", "-token", "-" + s, "y"}, []string{"x", "-token", m, "y"}},
		{[]string{"x", "--api-key=" + s, "y"}, []string{"x", "--api-key=" + m, "y"}},
		{[]string{"env", "API_KEY=" + s, "x"}, []string{"env", "API_KEY=" + m, "x"}},
		{[]string{"docker", "run", "--env=API_KEY=" + s, "x"}, []string{"docker", "run", "--env=API_KEY=" + m, "x"}},
		{[]string{"docker", "run", "-e", "DB_PASSWORD=a=b c", "x"}, []string{"docker", "run", "-e", "DB_PASSWORD=" + m, "x"}},
		{[]string{"x", "--with-token", "--token", s}, []string{"x", "--with-token", m, m}},
		{[]string{"x", "--password"}, []string{"x", "--password"}},
		{[]string{"curl", "-H", "Authorization: Bearer " + s, "https://u:p@h/"}, []string{"curl", "-H", "Authorization: " + m, "https://" + m + "@h/"}},
		{[]string{"echo", "ghp_" + "0123456789abcdefghijABCDEFGHIJ"}, []string{"echo", m}},
		{[]string{"docker", "login", "-u", "bob", "-p" + s, "reg"}, []string{"docker", "login", "-u", m, "-p" + m, "reg"}},
		{[]string{"agent", "-p", "use the key " + ant + ", then test"}, []string{"agent", "-p", "use the key " + m + ", then test"}},
		{[]string{"x", "--key", ant, "-k=" + ant}, []string{"x", "--key", m, "-k=" + m}},
		{[]string{"x", "--key", hex, "--key=" + hex, "KEY=" + hex}, []string{"x", "--key", m, "--key=" + m, "KEY=" + m}},
		{[]string{"curl", "-k", "https://h/", "--key", "client.pem"}, []string{"curl", "-k", "https://h/", "--key", "client.pem"}},
		{[]string{"curl", "-u", "bob:" + s, "https://h/"}, []string{"curl", "-u", "bob:" + m, "https://h/"}},
		{[]string{"curl", "-ubob:" + s, "--user=bob:" + s, "--proxy-user", "bob:" + s}, []string{"curl", "-ubob:" + m, "--user=bob:" + m, "--proxy-user", "bob:" + m}},
		{[]string{"sh", "-c", "curl -u bob:hunter2 https://h/ && curl --user 'bob:hunter2' x:y"}, []string{"sh", "-c", "curl -u bob:" + m + " https://h/ && curl --user 'bob:" + m + "' x:y"}},
		{[]string{"docker", "run", "-u", "1000", "x"}, []string{"docker", "run", "-u", "1000", "x"}},
		{[]string{"docker", "login", "-p", s, "reg"}, []string{"docker", "login", "-p", m, "reg"}},
	} {
		if got := RedactCommand(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("RedactCommand(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestClock(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewClock(func() time.Time { return now })
	for i, tc := range []struct{ step, want time.Duration }{
		{time.Second, time.Second},
		{1500 * time.Millisecond, 2500 * time.Millisecond},
		{8 * time.Hour, 3500 * time.Millisecond}, // a night of sleep
		{-time.Hour, 3500 * time.Millisecond},    // the time was set back
		{maxTick, 8500 * time.Millisecond},       // a busy PC
		{0, 8500 * time.Millisecond},
	} {
		now = now.Add(tc.step)
		if got, slept := c.Tick(); got != tc.want || slept != (tc.step == 8*time.Hour) {
			t.Fatalf("tick %d: %v, want %v; slept: %v", i, got, tc.want, slept)
		}
	}
}

// TestClockShortWakes: in Modern Standby, Windows lets programs run for a moment again and again.
func TestClockShortWakes(t *testing.T) {
	now := time.Unix(1000, 0)
	c := NewClock(func() time.Time { return now })
	for range 960 { // eight hours
		now = now.Add(30 * time.Second)
		if _, slept := c.Tick(); !slept {
			t.Fatal("not a sleep")
		}
	}
	if got, _ := c.Tick(); got > 16*time.Minute {
		t.Fatalf("a night used up %v", got)
	}
}

// TestImageHasTheCommands: the image build checks for every command that the two scripts run.
// Without one, each task would end at once, as if its own command had failed.
func TestImageHasTheCommands(t *testing.T) {
	b, err := os.ReadFile("../../../guest/sandbox/build-rootfs.sh")
	if err != nil {
		t.Fatal(err)
	}
	var checked []string
	for line := range strings.Lines(string(b)) {
		if list, ok := strings.CutPrefix(line, "for c in "); ok {
			list, _, _ = strings.Cut(list, ";")
			checked = append(checked, strings.Fields(list)...)
		}
	}
	for _, c := range []string{"stty", "setsid", "grep", "sleep"} {
		if !strings.Contains(wrapper+stopScript, c+" ") {
			t.Errorf("no script runs %s", c)
		}
		if !slices.Contains(checked, c) {
			t.Errorf("the build does not check for %s", c)
		}
	}
}

func TestRequest(t *testing.T) {
	env := []string{"API_KEY=s3cret", "PAGER=less", "HYPERBUTLER_TASK=mine"}
	req, key, err := Request(7, []string{"codex", "exec", "a b"}, env)
	if err != nil {
		t.Fatal(err)
	}
	if req.ID != "task-7" || req.Attach != "" || !slices.Equal(req.Argv[4:], []string{"codex", "exec", "a b"}) {
		t.Fatalf("%+v", req)
	}
	last := map[string]string{}
	for _, e := range req.Env {
		k, v, _ := strings.Cut(e, "=")
		last[k] = v
	}
	if last["HYPERBUTLER_TASK"] != key || last["PAGER"] != "less" || last["TERM"] != "dumb" || last["API_KEY"] != "s3cret" {
		t.Fatalf("env %q", req.Env)
	}
	if got := EnvNames(env); !slices.Equal(got, []string{"API_KEY", "PAGER", "HYPERBUTLER_TASK"}) {
		t.Fatalf("names %q", got)
	}
	if _, key2, _ := Request(7, []string{"x"}, nil); len(key) < 26 || key2 == key {
		t.Fatalf("keys %q and %q", key, key2)
	}
	stop := StopRequest(7, key)
	if stop.ID != "stop-7" || stop.Argv[len(stop.Argv)-1] != key || len(stop.Env) != 0 {
		t.Fatalf("%+v", stop) // the key in its environment would make the script find itself
	}
}

func TestRequestLimits(t *testing.T) {
	args := func(n int) []string { return slices.Repeat([]string{"a"}, n) }
	vars := func(n int) []string { return slices.Repeat([]string{"SECRETNAME=hunter2"}, n) }
	for _, tc := range []struct {
		name     string
		cmd, env []string
		ok       bool
	}{
		{"the most of both", args(252), vars(58), true},
		{"no command", nil, nil, false},
		{"253 arguments", args(253), nil, false},
		{"59 variables", args(1), vars(59), false},
		{"60 KiB", []string{strings.Repeat("a", 60<<10)}, nil, true},
		{"64 KiB", []string{strings.Repeat("a", 64<<10)}, nil, false},
		{"64 KiB once encoded", []string{strings.Repeat("\n", 40<<10)}, nil, false},
		{"64 KiB of variables", args(1), []string{"A=" + strings.Repeat("hunter2", 10<<10)}, false},
		{"a zero byte", []string{"hunter2\x00"}, nil, false},
		{"not UTF-8", []string{"hunter2\xff"}, nil, false},
		{"a variable without a value", args(1), []string{"hunter2"}, false},
		{"a variable without a name", args(1), []string{"=hunter2"}, false},
		{"a variable's value not UTF-8", args(1), []string{"A=hunter2\xff"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _, err := Request(1, tc.cmd, tc.env)
			if (err == nil) != tc.ok {
				t.Fatalf("error %v, want ok %v", err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), "hunter2") {
				t.Fatalf("the error tells a value: %v", err)
			}
			if len(req.Argv) > ctl.MaxArgs || len(req.Env) > ctl.MaxEnv {
				t.Fatalf("%d arguments, %d variables", len(req.Argv), len(req.Env))
			}
		})
	}
}

// FuzzRedactCommand: whatever stands around it, a secret where RedactCommand knows one does
// not come through, no argument gets lost, and the result fits a record.
func FuzzRedactCommand(f *testing.F) {
	f.Add("codex\nexec", " x", "fix the test")
	f.Add("docker\nlogin\n-p", "\"'=", "--token")
	f.Add("a=b=c\n--api-key", "\n:@", "-u")
	f.Fuzz(func(t *testing.T, before, tail, after string) {
		const marker = "hunter2Zq"
		secret := marker + tail
		split := func(s string) []string { return strings.Split(s, "\n") }
		for _, holder := range [][]string{
			{"--api-key", secret}, {"--api-key=" + secret}, {"API_KEY=" + secret}, {"--env=API_KEY=" + secret},
			{"-u", "bob:" + secret}, {"-ubob:" + secret},
		} {
			in := slices.Concat(split(before), holder, split(after))
			if len(in) > MaxArgs || strings.Contains(before+after, marker) {
				return
			}
			got := RedactCommand(in)
			size := 0
			for _, a := range got {
				size += len(a)
				if strings.Contains(a, marker) {
					t.Fatalf("RedactCommand(%q) kept the secret: %q", in, got)
				}
				if !utf8.ValidString(a) {
					t.Fatalf("RedactCommand(%q) is not UTF-8: %q", in, got)
				}
			}
			if len(got) != len(in) || size > maxCommand {
				t.Fatalf("RedactCommand(%q): %d arguments of %d, %d bytes", in, len(got), len(in), size)
			}
		}
	})
}
