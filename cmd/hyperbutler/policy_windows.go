package main

import (
	"fmt"
	"strings"
	"sync"

	"github.com/Higangssh/hyperbutler/internal/desktopimport"
	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/policy"
)

// machinePolicy is the machine's managed policy (ADR 0013), read once per command. A
// variable, so tests can set one.
var machinePolicy = sync.OnceValue(policy.Load)

// policyRefuses returns the error for a command the mandatory policy turns off, or nil.
// The refusal here is for a clear message; docs/policy.md says what holds against a user
// who goes around this program.
func policyRefuses(what, name string, on bool) error {
	if !on {
		return nil
	}
	return fmt.Errorf("%s is turned off by your organization's policy (%s)", what, engine.PolicyLocation(name))
}

// importPolicy refuses an import from Docker Desktop that copies images while the
// policy blocks image load: the copy goes through docker load, and would otherwise
// fail partway with a refusal the user did not ask for.
func importPolicy(sel desktopimport.Selection) error {
	if !sel.AllImages && len(sel.Images) == 0 {
		return nil
	}
	return policyRefuses("Importing images from Docker Desktop (it uses docker load)", policy.NameBlockImageLoad, machinePolicy().Mandatory.BlockImageLoad.V)
}

// policyChecks are doctor's lines about the machine's managed policy (REQ-POL-005):
// none without a policy. member says the user is in Hyper-V Administrators; st is the
// running engine's state, nil when none runs.
func policyChecks(p *policy.Policy, member bool, st *engine.State) []DoctorCheck {
	if !p.Any() {
		return nil
	}
	var out []DoctorCheck
	if bad := p.Blocking(); len(bad) > 0 {
		lines := make([]string, len(bad))
		for i, e := range bad {
			lines[i] = e.Error()
		}
		out = append(out, DoctorCheck{ID: "policy", Status: doctorFail,
			Summary: "the managed policy has values hyperbutler cannot use, so it does not start: " + strings.Join(lines, "; "),
			Fix:     "Ask your IT department to correct the policy (docs/policy.md)."})
	}
	var rec []string
	for _, e := range p.Errors {
		if e.Recommended {
			rec = append(rec, e.Error())
		}
	}
	if len(rec) > 0 {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorWarn,
			Summary: "recommended policy values that cannot be used are ignored: " + strings.Join(rec, "; ")})
	}
	gated := p.Mandatory.RegistryAllowList.Set
	if names := policyNames(p); len(names) > 0 {
		how := "hyperbutler applies it itself; it does not stop a user who edits its files or uses another Docker client (docs/policy.md)"
		var vm []string
		if gated {
			vm = append(vm, "RegistryAllowList, with the mirrors, insecure registries and CA certificates dockerd uses")
		}
		if p.Mandatory.BlockImageLoad.V {
			vm = append(vm, "BlockImageLoad")
		}
		var enforced []string
		if len(vm) > 0 {
			enforced = append(enforced, "the VM enforces "+strings.Join(vm, ", and "))
		}
		if p.Mandatory.DisableSandbox.V {
			enforced = append(enforced, "the broker service enforces DisableSandbox")
		}
		if len(enforced) > 0 {
			how = strings.Join(enforced, "; ") + "; hyperbutler applies any others itself (docs/policy.md)"
		}
		out = append(out, DoctorCheck{ID: "policy", Status: doctorInfo,
			Summary: fmt.Sprintf(`managed policy in force (HKLM\%s): %s. %s`,
				policy.KeyPath, strings.Join(names, ", "), how)})
	}
	if gated {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorInfo,
			Summary: "with RegistryAllowList set, dockerd does not trust the certificates of your own Windows store or of ca.extraFile, only the standard ones and the ones your IT department installs for the whole PC"})
	}
	if member && !p.Mandatory.IsZero() {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorWarn,
			Summary: "your account is in Hyper-V Administrators, which can run a VM without hyperbutler's policy",
			Fix:     "If the policy must hold, your IT department removes you from Hyper-V Administrators (docs/policy.md)."})
	}
	if st != nil && st.Daemon != nil && st.Daemon.PolicyMissing {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorWarn,
			Summary: "dockerd runs without the registry settings of the policy (RegistryMirrors, InsecureRegistries): it refused them: " + st.Daemon.Error,
			Fix:     "Ask your IT department to check the values; hyperbutler config daemon validate shows the file's own problems."})
	}
	if st != nil && st.Phase.Live() && st.PolicyMode == engine.PolicyAdvisory {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorWarn,
			Summary: "the running VM does not enforce the managed policy: the HCS access broker predates enforced policy, or hyperbutler runs in developer mode; only hyperbutler's own checks apply",
			Fix:     "Your IT department installs the current hyperbutler (its broker enforces the policy in the VM)."})
	}
	if st != nil && st.Phase.Live() && st.PolicyDigest != p.Digest() {
		out = append(out, DoctorCheck{ID: "policy", Status: doctorWarn,
			Summary: "the running engine started with another policy; the current one applies after a restart",
			Fix:     "hyperbutler restart"})
	}
	return out
}

// policyNames lists the policy values that are set, mandatory first.
func policyNames(p *policy.Policy) []string {
	var out []string
	for _, v := range []struct {
		rec  bool
		vals policy.Values
	}{{false, p.Mandatory}, {true, p.Recommended}} {
		for _, n := range v.vals.SetNames() {
			if v.rec {
				n += " (recommended)"
			}
			out = append(out, n)
		}
	}
	return out
}
