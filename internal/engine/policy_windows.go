package engine

import (
	"fmt"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/policy"
)

// PolicyError is the error a policy with mandatory values that do not parse gives
// (CodePolicyInvalid), or nil. The engine does not start with one: running without a
// value IT set would be silently weaker than the policy.
func PolicyError(p *policy.Policy) error {
	bad := p.Blocking()
	if len(bad) == 0 {
		return nil
	}
	msgs := make([]string, len(bad))
	for i, e := range bad {
		msgs[i] = e.Error()
	}
	return codeErr(CodePolicyInvalid, fmt.Errorf("your organization's policy has values hyperbutler cannot use, so it does not start:\n  %s\nAsk your IT department to correct them", strings.Join(msgs, "\n  ")))
}
