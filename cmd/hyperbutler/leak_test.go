package main

import (
	"os"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/leaktest"
)

// TestMain fails the package's tests if any goroutine is still running after
// they finish (ADR 0003, guardrail 1). The container list's tests open winipc pipes,
// whose completion-port goroutine lives as long as the process.
func TestMain(m *testing.M) {
	leaktest.VerifyTestMain(m, leaktest.IgnoreIOCP)
}

// Code under test that starts this program in the background gets this binary, which would
// ignore the command and run every test again, and those start it again.
func init() {
	if len(os.Args) > 1 && (os.Args[1] == "engine" || os.Args[1] == "sandbox") {
		os.Exit(3)
	}
}
