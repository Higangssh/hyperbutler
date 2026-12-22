package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Sessions that start together all grant their VM access to the one system disk. Windows
// reads the file's access list, adds an entry and writes it back, so without a lock one grant
// undoes another and that VM does not start: "access denied".
func TestGrantsAtTheSameTime(t *testing.T) {
	const vms = 6
	for round := range 15 {
		p := filepath.Join(t.TempDir(), "disk")
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := GrantVMAccess("hyperbutler-test-first", p); err != nil {
			t.Skipf("no HcsGrantVmAccess here: %v", err)
		}
		var wg sync.WaitGroup
		for i := range vms {
			wg.Go(func() {
				if err := GrantVMAccess(fmt.Sprintf("hyperbutler-test-%d-%d", round, i), p); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		sids, err := AccountsOnFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(sids) != vms+1 {
			t.Fatalf("round %d: %d of %d VMs have access", round, len(sids), vms+1)
		}
	}
}
