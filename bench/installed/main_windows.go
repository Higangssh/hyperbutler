// Command installed is the MCP part of bench/installed/run.ps1: it starts an installed
// `hyperbutler mcp`, hands work to agent sandboxes as an AI client would, and checks what
// comes back. It prints PASS/FAIL per check and exits 1 if any failed.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type client struct {
	ctx    context.Context
	cs     *mcp.ClientSession
	failed *int
}

func main() {
	exe := flag.String("hyperbutler", "", "the installed hyperbutler.exe")
	work := flag.String("work", "", "an empty folder for the test projects")
	flag.Parse()
	if *exe == "" || *work == "" {
		flag.Usage()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	failed := 0
	if err := run(ctx, *exe, *work, &failed); err != nil {
		fmt.Println("FAIL  mcp:", err)
		failed++
	}
	if failed > 0 {
		fmt.Printf("%d MCP check(s) failed\n", failed)
		cancel()
		os.Exit(1) //nolint:gocritic // the deferred cancel ran above
	}
	fmt.Println("all MCP checks passed")
}

func run(ctx context.Context, exe, work string, failed *int) error {
	listed, other := filepath.Join(work, "listed"), filepath.Join(work, "other")
	for _, d := range []string{listed, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(listed, "a.txt"), []byte("one\ntwo\n"), 0o600); err != nil {
		return err
	}
	c, err := connect(ctx, exe, failed, "--allow-write", "--allow-sandbox="+listed, "--sandbox-allow=registry.npmjs.org")
	if err != nil {
		return err
	}
	defer func() { _ = c.cs.Close() }()

	_, refused := c.call("sandbox_run", map[string]any{"folder": other, "command": []string{"true"}})
	c.check("a folder that is not listed is refused", refused, "")

	script := `printf 'one\nTWO\n' > a.txt; echo new > new.txt; echo TOKEN=left-out-secret > .env
for h in registry.npmjs.org example.com; do curl -s -o /dev/null -m 8 -w "$h %{http_code}\n" https://$h/; done
exit 3`
	r, refused := c.call("sandbox_run", map[string]any{"folder": listed, "limitMinutes": 10, "command": []string{"bash", "-c", script}})
	session, _ := r["session"].(string)
	c.check("a task starts in a listed folder", !refused && session != "", r)
	if session == "" {
		return nil
	}
	c.check("the task ends with its own exit code", c.wait(session, func(t map[string]any) bool {
		return t["state"] == "exited" && t["exitCode"] == 3.0
	}), "")
	out, _ := c.call("sandbox_output", map[string]any{"session": session})
	text, _ := out["untrustedText"].(string)
	c.check("only the allowed host is reachable", strings.Contains(text, "registry.npmjs.org 200") && strings.Contains(text, "example.com 000"), text)
	ch, _ := c.call("sandbox_changes", map[string]any{"session": session})
	c.check("the changes are listed", ch["total"] == 3.0, ch)
	env, _ := c.call("sandbox_changes", map[string]any{"session": session, "path": ".env"})
	b, _ := json.Marshal(env)
	c.check("a secret in a change is not shown", len(env) > 0 && !strings.Contains(string(b), "left-out-secret"), string(b))
	host, err := os.ReadFile(filepath.Join(listed, "a.txt")) //nolint:gosec // G304: this test's own file
	c.check("the folder on this computer did not change", err == nil && string(host) == "one\ntwo\n", string(host))

	_, refused = c.call("sandbox_task_start", map[string]any{"session": session, "command": []string{"sleep", "300"}})
	c.check("a second task starts in the session", !refused, "")
	_, refused = c.call("sandbox_task_stop", map[string]any{"session": session})
	c.check("a task can be stopped", !refused && c.wait(session, func(t map[string]any) bool { return t["state"] != "running" }), "")
	return nil
}

func connect(ctx context.Context, exe string, failed *int, flags ...string) (*client, error) {
	cmd := exec.CommandContext(ctx, exe, append([]string{"mcp"}, flags...)...) //nolint:gosec // G204: the caller names the program to test
	cmd.Stderr = os.Stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "installed-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, fmt.Errorf("start %s mcp: %w", exe, err)
	}
	return &client{ctx: ctx, cs: cs, failed: failed}, nil
}

// call returns a tool's JSON answer, and whether the tool refused.
func (c *client) call(tool string, args map[string]any) (map[string]any, bool) {
	res, err := c.cs.CallTool(c.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return map[string]any{"error": err.Error()}, true
	}
	v := map[string]any{}
	for _, p := range res.Content {
		if t, ok := p.(*mcp.TextContent); ok && json.Unmarshal([]byte(t.Text), &v) != nil {
			v["text"] = t.Text
		}
	}
	return v, res.IsError
}

// wait asks for the session's newest task until done says so, for at most a minute.
func (c *client) wait(session string, done func(task map[string]any) bool) bool {
	for range 6 {
		r, refused := c.call("sandbox_task", map[string]any{"session": session, "waitSeconds": 10})
		t, _ := r["task"].(map[string]any)
		if !refused && t != nil && done(t) {
			return true
		}
		if refused || t == nil || t["state"] != "running" {
			fmt.Printf("      task: %v\n", r)
			return false
		}
	}
	return false
}

func (c *client) check(what string, ok bool, detail any) {
	if ok {
		fmt.Println("PASS ", what)
		return
	}
	*c.failed++
	fmt.Printf("FAIL  %s  %v\n", what, detail)
}
