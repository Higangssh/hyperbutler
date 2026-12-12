package engine

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Higangssh/hyperbutler/internal/diag"
	"github.com/Higangssh/hyperbutler/internal/dockerenv"
	"github.com/Higangssh/hyperbutler/internal/netstack"
	"github.com/Higangssh/hyperbutler/internal/transport"
)

// The state directory's JSON files. Each parser is strict: one JSON object of the
// current version, no unknown fields, no trailing data, every field in range. A file
// that fails to parse is reported, never guessed at. They are fuzzed in files_test.go.

// maxFileSize bounds every state file read.
const maxFileSize = 64 << 10

// Phase is where the engine is in its life.
type Phase string

const (
	PhaseStarting Phase = "starting" // booting; the Docker API is not answering yet
	PhaseRunning  Phase = "running"  // dockerd answers on the pipe
	PhaseStopping Phase = "stopping" // shutting the guest down
	PhaseStopped  Phase = "stopped"  // exited cleanly
	PhaseFailed   Phase = "failed"   // exited with Error
)

func (p Phase) valid() bool {
	switch p {
	case PhaseStarting, PhaseRunning, PhaseStopping, PhaseStopped, PhaseFailed:
		return true
	}
	return false
}

// Live reports whether an engine in this phase still has (or is about to have) a VM.
func (p Phase) Live() bool { return p == PhaseStarting || p == PhaseRunning || p == PhaseStopping }

// Error codes in State.ErrorCode, for the CLI to explain.
const (
	CodeHCSAccessDenied = "hcs-access-denied" // not in Hyper-V Administrators (ADR 0004)
	// CodeHCSSignInPending: refused as above, but the account is in the group already;
	// Windows applies the membership at the next sign-in (just after the MSI added it).
	CodeHCSSignInPending = "hcs-sign-in-pending"
	CodePipeInUse        = "pipe-in-use" // another program serves the Docker pipe
	CodeAlreadyRunning   = "already-running"
	CodeVMExited         = "vm-exited" // the guest powered off or crashed on its own
	// CodeBrokerLost: the connection to the HCS access broker ended (the service stopped,
	// restarted or crashed), and with it the lease: the broker terminated the VM.
	CodeBrokerLost = "broker-lost"
	// The HCS access broker could not boot the VM (ADR 0004, Installer (M4)):
	// CodeBrokerUnavailable, it does not answer on its pipe; CodeBrokerRefused, it
	// answered with an error (the data directory, its image, the caller);
	// CodeBrokerSquatted, another program holds one of its pipe names; CodeBrokerOld,
	// its protocol is older than this hyperbutler's.
	CodeBrokerUnavailable = "broker-unavailable"
	CodeBrokerRefused     = "broker-refused"
	CodeBrokerSquatted    = "broker-squatted"
	CodeBrokerOld         = "broker-old"
	CodeDataDisk          = "data-disk"
	// CodePolicyInvalid: a value of the machine's mandatory policy (ADR 0013) does not
	// parse, so the engine does not start rather than run without it.
	CodePolicyInvalid = "policy-invalid"
	// CodePolicyGuest: the guest image cannot take, or refused, the policy document
	// the VM booted with, so its dockerd does not start.
	CodePolicyGuest = "policy-guest"
	// CodePolicyChanged: the broker's and this engine's guest policy documents differ
	// (ADR 0013, phase 2): the machine's policy changed since the engine read it, or the
	// two are from releases that build the document differently. Starting again picks
	// up a changed policy.
	CodePolicyChanged = "policy-changed"
	// CodePolicyUnenforceable: the broker or the guest image cannot enforce the
	// machine's policy (an older guest image, or a document over its limit), so no
	// dockerd is started without it.
	CodePolicyUnenforceable = "policy-unenforceable"
)

// State is what the engine publishes about itself in state.json.
type State struct {
	Version int   `json:"version"`
	Phase   Phase `json:"phase"`
	// PID and PIDCreated identify the engine process. PIDCreated is its creation time
	// (FILETIME, 100 ns units), so a reused PID is never taken for the engine.
	PID        int    `json:"pid"`
	PIDCreated int64  `json:"pidCreated"`
	VMID       string `json:"vmId,omitempty"`
	RuntimeID  string `json:"runtimeId,omitempty"`
	// PastRuntimeIDs are the runtime ids of this installation's VMs, the newest last
	// (at most MaxPastRuntimeIDs): each is recorded before the VM is given access to a
	// file, and carried from start to start. `hyperbutler uninstall` removes the access
	// entries of these VMs only, never of a VM another installation or user runs.
	PastRuntimeIDs []string  `json:"pastRuntimeIds,omitempty"`
	Pipe           string    `json:"pipe"`
	DataDir        string    `json:"dataDir"`
	Started        time.Time `json:"started"`
	// ReadyMillis is the time from Started until dockerd answered, 0 before that.
	ReadyMillis int64     `json:"readyMillis,omitempty"`
	Updated     time.Time `json:"updated"`
	Error       string    `json:"error,omitempty"`
	ErrorCode   string    `json:"errorCode,omitempty"`
	// Daemon is the guest's daemon.json delivery (REQ-UX-007), once there was one.
	Daemon *DaemonState `json:"daemonConfig,omitempty"`
	// ImageDir is the directory of the guest image the engine runs, so `hyperbutler
	// restart` can start the same one.
	ImageDir string `json:"imageDir,omitempty"`
	// HostGateway is the host gateway setting in effect (REQ-NET-004), once the guest
	// network is up.
	HostGateway *HostGatewayState `json:"hostGateway,omitempty"`
	// UnpublishedPorts are the published ports of running containers that the engine
	// could not mirror on the host's loopback (REQ-NET-001), because a host program
	// holds them. A container's ports are published all together or not at all, so
	// every port of such a container is listed. A `docker run` or `docker start` through
	// the engine fails instead; this lists what a restart policy started, or what lost a
	// race with a host program after the start was checked.
	UnpublishedPorts []UnpublishedPort `json:"unpublishedPorts,omitempty"`
	// PublishedPorts are the host ports the engine mirrors on 127.0.0.1 and [::1] for
	// running containers (REQ-NET-001), sorted. `status` names other programs that
	// listen on them too (REQ-NET-005, issue #2).
	PublishedPorts []uint16 `json:"publishedPorts,omitempty"`
	// Executable and ExecutableVersion are the engine's hyperbutler.exe and its version
	// (REQ-PLAT-008), so a start from another folder or release can say which one runs.
	Executable        string `json:"executable,omitempty"`
	ExecutableVersion string `json:"executableVersion,omitempty"`
	// PolicyDigest is the digest of the machine's policy the engine started with
	// (policy.Digest, ADR 0013), so doctor can tell a policy changed since.
	PolicyDigest string `json:"policyDigest,omitempty"`
	// PolicyMode says how the machine's policy applies to the running VM (ADR 0013,
	// phase 2): PolicyEnforced, the guest holds it; PolicyAdvisory, only this engine
	// does (the broker predates phase 2, or developer mode); empty, no policy.
	PolicyMode string `json:"policyMode,omitempty"`
	// GuardPause is set while the free-space guard keeps the VM paused (REQ-DISK-010).
	GuardPause *GuardPauseState `json:"guardPause,omitempty"`
	// GuestFS is the guest file system on the data disk as hyperbutlerd last reported
	// it (REQ-DISK-009): guest-reported, for display only.
	GuestFS *GuestFSState `json:"guestFs,omitempty"`
}

// GuestFSState is the size and free space of the guest's data file system.
type GuestFSState struct {
	SizeBytes uint64    `json:"sizeBytes"`
	FreeBytes uint64    `json:"freeBytes"`
	Updated   time.Time `json:"updated"`
}

// UsedBytes is the space in use.
func (g *GuestFSState) UsedBytes() uint64 { return g.SizeBytes - min(g.FreeBytes, g.SizeBytes) }

// UsedPercent is the share in use, 0 to 100.
func (g *GuestFSState) UsedPercent() float64 {
	if g.SizeBytes == 0 {
		return 0
	}
	return float64(g.UsedBytes()) * 100 / float64(g.SizeBytes)
}

// UnpublishedPort is one port in State.UnpublishedPorts.
type UnpublishedPort struct {
	Container string    `json:"container"` // the first 12 digits of the container ID
	Port      uint16    `json:"port"`      // the host port
	Reason    string    `json:"reason"`    // in Docker's words ("Ports are not available: ...")
	Since     time.Time `json:"since"`
}

// MaxUnpublishedPorts bounds State.UnpublishedPorts.
const MaxUnpublishedPorts = 256

// MaxPublishedPorts bounds State.PublishedPorts: every port takes two of the engine's
// at most 256 host listeners (maxAutoPublished).
const MaxPublishedPorts = 128

// Validate reports the first field out of range.
func (u *UnpublishedPort) Validate() error {
	if len(u.Container) != 12 || !validContainerID(u.Container+strings.Repeat("0", 52)) {
		return fmt.Errorf("unpublished port: bad container id %q", u.Container)
	}
	if u.Port == 0 {
		return errors.New("unpublished port: port 0")
	}
	if len(u.Reason) > maxErrorLen || !utf8.ValidString(u.Reason) {
		return errors.New("unpublished port: reason too long or not UTF-8")
	}
	return nil
}

// GuardPauseState is a pause by the free-space guard (REQ-DISK-004): the host volume
// had less free space than the guard's floor.
type GuardPauseState struct {
	// Volume is the host volume that holds the data disk ("C:", or a mount folder).
	Volume string `json:"volume"`
	// FreeBytes is the volume's free space at the last update (the engine refreshes it
	// while paused); ResumeAtBytes is the free space at which the VM resumes.
	FreeBytes     uint64    `json:"freeBytes"`
	ResumeAtBytes uint64    `json:"resumeAtBytes"`
	Since         time.Time `json:"since"`
}

// HostGatewayState is the host gateway setting the running engine applies.
type HostGatewayState struct {
	// Address is the guest-side address host.docker.internal resolves to.
	Address string `json:"address"`
	Enabled bool   `json:"enabled"`
	// Ports is the forwarded port list in canonical form ("all", "80,8000-8100").
	Ports string `json:"ports"`
	// Reloads counts the settings reloads the engine applied (`hyperbutler config set
	// hostGateway.*` waits for it to grow); Error is the last reload's failure.
	Reloads uint64 `json:"reloads"`
	Error   string `json:"error,omitempty"`
}

// Validate reports the first field out of range.
func (h *HostGatewayState) Validate() error {
	if a, err := netip.ParseAddr(h.Address); err != nil || !a.Is4() {
		return fmt.Errorf("host gateway: bad address %q", h.Address)
	}
	if _, err := netstack.ParsePortList(h.Ports); err != nil {
		return fmt.Errorf("host gateway: %w", err)
	}
	if len(h.Error) > maxErrorLen || !utf8.ValidString(h.Error) {
		return errors.New("host gateway: error text too long or not UTF-8")
	}
	return nil
}

const stateVersion = 1

// MaxPastRuntimeIDs bounds State.PastRuntimeIDs. A VM's access entry is normally
// revoked as it stops; only crashes leave one, so 16 starts cover far more than the
// entries any one file collects.
const MaxPastRuntimeIDs = 16

// RecordRuntimeID adds rid (lowercase) to PastRuntimeIDs, or moves it to the end, and
// drops the oldest beyond MaxPastRuntimeIDs.
func (s *State) RecordRuntimeID(rid string) {
	rid = strings.ToLower(rid)
	if rid == "" || !validToken(rid, 40, true) {
		return
	}
	out := make([]string, 0, len(s.PastRuntimeIDs)+1)
	for _, id := range s.PastRuntimeIDs {
		if id != rid {
			out = append(out, id)
		}
	}
	out = append(out, rid)
	if len(out) > MaxPastRuntimeIDs {
		out = out[len(out)-MaxPastRuntimeIDs:]
	}
	s.PastRuntimeIDs = out
}

const (
	maxErrorLen = 4096
	maxVMIDLen  = 64
	maxPID      = 1 << 31
)

// Validate reports the first field out of range.
func (s *State) Validate() error {
	switch {
	case s.Version != stateVersion:
		return fmt.Errorf("state: version %d, want %d", s.Version, stateVersion)
	case !s.Phase.valid():
		return fmt.Errorf("state: unknown phase %q", s.Phase)
	case s.PID < 0 || s.PID >= maxPID:
		return fmt.Errorf("state: pid %d out of range", s.PID)
	case s.PIDCreated < 0:
		return errors.New("state: negative process creation time")
	case s.ReadyMillis < 0:
		return errors.New("state: negative ready time")
	case len(s.Error) > maxErrorLen || !utf8.ValidString(s.Error):
		return errors.New("state: error text too long or not UTF-8")
	case !validToken(s.ErrorCode, 64, false):
		return fmt.Errorf("state: bad error code %q", s.ErrorCode)
	case s.VMID != "" && (!validToken(s.VMID, maxVMIDLen, true) || !strings.HasPrefix(s.VMID, "hyperbutler-")):
		return fmt.Errorf("state: bad VM id %q", s.VMID)
	case s.RuntimeID != "" && !validToken(s.RuntimeID, 40, true):
		return fmt.Errorf("state: bad runtime id %q", s.RuntimeID)
	case len(s.PastRuntimeIDs) > MaxPastRuntimeIDs:
		return fmt.Errorf("state: %d past runtime ids, at most %d", len(s.PastRuntimeIDs), MaxPastRuntimeIDs)
	case s.DataDir != "" && !filepath.IsAbs(s.DataDir):
		return fmt.Errorf("state: data dir %q is not absolute", s.DataDir)
	case s.ImageDir != "" && badPath(s.ImageDir):
		return fmt.Errorf("state: bad image dir %q", s.ImageDir)
	case s.Executable != "" && badPath(s.Executable):
		return fmt.Errorf("state: bad executable %q", s.Executable)
	case len(s.ExecutableVersion) > 128 || !printableText(s.ExecutableVersion):
		return fmt.Errorf("state: bad executable version %q", s.ExecutableVersion)
	case s.GuardPause != nil && (s.GuardPause.Volume == "" || len(s.GuardPause.Volume) > 1024 || !printableText(s.GuardPause.Volume)):
		return fmt.Errorf("state: bad paused volume %q", s.GuardPause.Volume)
	case s.GuestFS != nil && (s.GuestFS.SizeBytes == 0 || s.GuestFS.FreeBytes > s.GuestFS.SizeBytes):
		return errors.New("state: guest file system free space out of range")
	}
	for _, id := range s.PastRuntimeIDs {
		if id == "" || !validToken(id, 40, true) {
			return fmt.Errorf("state: bad past runtime id %q", id)
		}
	}
	if s.Pipe != "" {
		if err := transport.ValidatePipeName(s.Pipe); err != nil {
			return fmt.Errorf("state: %w", err)
		}
	}
	if s.Phase.Live() && s.PID == 0 {
		return errors.New("state: a live phase without a pid")
	}
	if s.Daemon != nil {
		if err := s.Daemon.Validate(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
	}
	if s.HostGateway != nil {
		if err := s.HostGateway.Validate(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
	}
	if len(s.UnpublishedPorts) > MaxUnpublishedPorts {
		return fmt.Errorf("state: %d unpublished ports, at most %d", len(s.UnpublishedPorts), MaxUnpublishedPorts)
	}
	for i := range s.UnpublishedPorts {
		if err := s.UnpublishedPorts[i].Validate(); err != nil {
			return fmt.Errorf("state: %w", err)
		}
	}
	if len(s.PublishedPorts) > MaxPublishedPorts {
		return fmt.Errorf("state: %d published ports, at most %d", len(s.PublishedPorts), MaxPublishedPorts)
	}
	for i, p := range s.PublishedPorts {
		if p == 0 || (i > 0 && p <= s.PublishedPorts[i-1]) {
			return errors.New("state: published ports not sorted, unique and nonzero")
		}
	}
	return nil
}

// badPath reports whether p is not an absolute path of at most 1024 bytes of UTF-8.
func badPath(p string) bool {
	return !filepath.IsAbs(p) || len(p) > 1024 || !utf8.ValidString(p) || strings.ContainsRune(p, 0)
}

// printableText reports whether s is UTF-8 without control characters.
func printableText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// validToken accepts lowercase letters, digits and '-', and with digitsFirst also a
// leading digit; empty is valid.
func validToken(s string, maxLen int, digitsFirst bool) bool {
	if len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c == '-':
		case c >= '0' && c <= '9':
			if i == 0 && !digitsFirst {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// ParseState decodes and validates state.json.
func ParseState(b []byte) (*State, error) {
	var s State
	if err := decodeStrict(b, &s); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	// An empty list reads as none, as it is written (omitempty).
	if len(s.PastRuntimeIDs) == 0 {
		s.PastRuntimeIDs = nil
	}
	if len(s.UnpublishedPorts) == 0 {
		s.UnpublishedPorts = nil
	}
	if len(s.PublishedPorts) == 0 {
		s.PublishedPorts = nil
	}
	return &s, nil
}

// Settings are the user's choices, kept in settings.json. `hyperbutler config` reads and
// changes them (REQ-UX-006); internal/config describes each key.
type Settings struct {
	Version int `json:"version"`
	// DataDir holds the data disk (REQ-DISK-007). DataDir and DiskSize are recorded when
	// settings.json is created and pin the data disk: they change only while there is
	// no data disk yet.
	DataDir string `json:"dataDir"`
	// DiskSize is the data disk's virtual size in bytes, used when it is created.
	DiskSize uint64 `json:"diskSizeBytes"`
	// MemoryMB and CPUs size the VM; 0 means the default (Memory, CPUCount).
	MemoryMB int `json:"memoryMB,omitempty"`
	CPUs     int `json:"cpus,omitempty"`
	// Pipe is the Docker API pipe; empty means transport.DefaultPipeName. Another name
	// lets two installations (or a development harness) run side by side.
	Pipe string `json:"pipe,omitempty"`
	// MemoryLimit is the engine process's Go soft memory limit in GOMEMLIMIT syntax
	// ("256MiB", "off"). Empty means DefaultEngineMemoryLimit. The GOMEMLIMIT
	// environment variable overrides it (ADR 0003, guardrail 4).
	MemoryLimit string `json:"memoryLimit,omitempty"`
	// ManageContext says whether `hyperbutler start` creates and selects the
	// "hyperbutler" docker context; nil means yes.
	ManageContext *bool `json:"manageContext,omitempty"`
	// FrameCheck says whether every frame between the engine and the guest carries a
	// CRC-32C (ADR 0006, "Integrity"); nil means yes. Off only trades that safety for
	// a few percent of throughput on multi-Gbit/s local paths.
	FrameCheck *bool `json:"frameCheck,omitempty"`
	// HostGatewayEnabled says whether containers reach this host's loopback as
	// host.docker.internal (REQ-NET-004); nil means yes, as in Docker Desktop.
	HostGatewayEnabled *bool `json:"hostGatewayEnabled,omitempty"`
	// HostGatewayPorts limits the host gateway to these ports (netstack.ParsePortList
	// syntax, "5432,8000-8100"); empty means every port.
	HostGatewayPorts string `json:"hostGatewayPorts,omitempty"`
	// PreviousContext is the docker context that was selected when `hyperbutler start`
	// first selected its own ("default" for docker's default), so `hyperbutler
	// uninstall` can select it again (REQ-UX-010). Not a user setting.
	PreviousContext string `json:"previousDockerContext,omitempty"`
	// CreatedDataDir is the data directory `hyperbutler start` created because it did not
	// exist, so `hyperbutler uninstall` removes it (when empty) and never a directory the
	// user made. Empty for the state directory and in settings from before it was
	// recorded. Not a user setting.
	CreatedDataDir string `json:"createdDataDir,omitempty"`
	// CAImport says whether the guest's dockerd trusts the CA certificates of the
	// Windows root stores too (REQ-UX-009); nil means yes.
	CAImport *bool `json:"caImport,omitempty"`
	// CAExtraFile is a PEM file of more CA certificates for dockerd to trust, as the
	// user named it. `config set` copies it to Layout.CAExtraPath, and only that copy
	// is read at boot and apply; CAExtraSHA256 is the copy's SHA-256.
	CAExtraFile   string `json:"caExtraFile,omitempty"`
	CAExtraSHA256 string `json:"caExtraFileSha256,omitempty"`
	// HTTPProxy, HTTPSProxy and NoProxy are dockerd's proxy settings (HTTP_PROXY,
	// HTTPS_PROXY, NO_PROXY). The URLs may carry credentials: they are shown only
	// through dockerenv.Redact.
	HTTPProxy  string `json:"httpProxy,omitempty"`
	HTTPSProxy string `json:"httpsProxy,omitempty"`
	NoProxy    string `json:"noProxy,omitempty"`
	// UpdateCheck says whether `start` and `status` ask GitHub at most once a day
	// whether a newer release exists (REQ-UX-022); nil means the machine's default
	// (UpdateCheckDefault: yes, unless the installer's box was unticked).
	UpdateCheck *bool `json:"updateCheck,omitempty"`
	// Autostart records that `config set autostart true` asked for the sign-in task
	// (REQ-UX-015). The task in Task Scheduler is what starts the engine.
	Autostart bool `json:"autostart,omitempty"`
	// GUIStartOnOpen says whether opening the GUI starts a stopped engine (REQ-UX-016);
	// by default it never does, and shows a Start button instead.
	GUIStartOnOpen bool `json:"guiStartOnOpen,omitempty"`
	// GUILanguage is the GUI's language (REQ-UX-013): one of GUILanguages, or
	// GUILanguageAuto for the Windows display language. Empty means nobody chose one
	// yet: the GUI follows Windows then too, and asks once, the first time it opens.
	GUILanguage string `json:"guiLanguage,omitempty"`
}

// GUILanguages are the languages the GUI ships.
// ("en" first, the rest in lexicographic order)
var GUILanguages = []string{"en", "ja", "ko"}

// GUILanguageAuto is gui.language chosen as "follow the Windows display language".
const GUILanguageAuto = "auto"

// GUILanguageChosen reports whether the GUI's language was chosen (in the window's
// first-open picker, in its settings or with `config set gui.language`): the window
// then opens in it without asking.
func (s *Settings) GUILanguageChosen() bool { return s != nil && s.GUILanguage != "" }

// UpdateChecked reports whether the update check is on: the user's setting, or the
// machine's default when there is none.
func (s *Settings) UpdateChecked() bool {
	if s.UpdateCheck == nil {
		return UpdateCheckDefault()
	}
	return *s.UpdateCheck
}

// UpdateCheckDefault is the update check's default for users who never set it: on,
// unless the MSI's "Check GitHub for new versions" box was unticked, which leaves
// UpdateCheck = 0 under HKLM\SOFTWARE\hyperbutler (updatecheck_windows.go). A variable,
// so tests can replace it.
var UpdateCheckDefault = func() bool { return true }

// CAImported reports whether the Windows root stores are imported.
func (s *Settings) CAImported() bool { return s.CAImport == nil || *s.CAImport }

// HostGateway is the host gateway setting of s. The ports were checked by Validate.
func (s *Settings) HostGateway() netstack.HostGateway {
	ports, _ := netstack.ParsePortList(s.HostGatewayPorts)
	return netstack.HostGateway{Enabled: s.HostGatewayEnabled == nil || *s.HostGatewayEnabled, Ports: ports}
}

// Defaults of Settings values.
const (
	DefaultDiskSize = 64 << 30
	DefaultMemoryMB = 4096
)

// DefaultCPUs is the CPU count of a VM whose settings name none: half the host's
// logical CPUs, from 2 to 8, and never more than the host has.
func DefaultCPUs(hostCPUs int) int {
	n := min(max(hostCPUs/2, 2), 8)
	if hostCPUs > 0 {
		n = min(n, hostCPUs)
	}
	return n
}

// Memory is the guest memory in MiB.
func (s *Settings) Memory() int {
	if s.MemoryMB == 0 {
		return DefaultMemoryMB
	}
	return s.MemoryMB
}

// CPUCount is the VM's CPU count on a host with hostCPUs logical CPUs.
func (s *Settings) CPUCount(hostCPUs int) int {
	if s.CPUs == 0 {
		return DefaultCPUs(hostCPUs)
	}
	return s.CPUs
}

// ContextManaged reports whether start manages the docker context.
func (s *Settings) ContextManaged() bool { return s.ManageContext == nil || *s.ManageContext }

// FrameChecked reports whether the guest link's per-frame CRC is on.
func (s *Settings) FrameChecked() bool { return s.FrameCheck == nil || *s.FrameCheck }

// DefaultEngineMemoryLimit is the engine's Go soft memory limit when settings.json sets
// none. The engine's live heap is a few MiB (ADR 0003), so the limit acts only on
// runaway growth: the GC works harder long before the host would page.
const DefaultEngineMemoryLimit = "256MiB"

// EngineMemoryLimit is the memory limit the engine process applies.
func (s *Settings) EngineMemoryLimit() string {
	if s.MemoryLimit == "" {
		return DefaultEngineMemoryLimit
	}
	return s.MemoryLimit
}

// ValidateMemoryLimit checks an engine memory limit in GOMEMLIMIT syntax: "off", or a
// byte count of at least diag.MinMemoryLimit.
func ValidateMemoryLimit(v string) error {
	n, err := diag.ParseMemoryLimit(v)
	if err != nil {
		return err
	}
	if n < diag.MinMemoryLimit {
		return fmt.Errorf("memory limit %q is below %d MiB", v, diag.MinMemoryLimit>>20)
	}
	return nil
}

// SettingsVersion is the current settings.json version.
const SettingsVersion = 1

// Bounds of Settings values.
const (
	MinDiskSize = 4 << 30
	MaxDiskSize = 16 << 40 // well below the VHDX limit of 64 TiB
	MinMemoryMB = 1024     // dockerd does not start in 512 MB
	MaxMemoryMB = 1 << 20
	MaxCPUs     = 256
)

// Validate reports the first field out of range.
func (s *Settings) Validate() error {
	switch {
	case s.Version != SettingsVersion:
		return fmt.Errorf("settings: version %d, want %d", s.Version, SettingsVersion)
	case !filepath.IsAbs(s.DataDir) || len(s.DataDir) > 1024 || !utf8.ValidString(s.DataDir) || strings.ContainsRune(s.DataDir, 0):
		return fmt.Errorf("settings: data dir %q must be an absolute path", s.DataDir)
	case s.DiskSize < MinDiskSize || s.DiskSize > MaxDiskSize || s.DiskSize%(1<<20) != 0:
		return fmt.Errorf("settings: disk size %d must be a multiple of 1 MiB from %s to %s", s.DiskSize, FormatSize(MinDiskSize), FormatSize(MaxDiskSize))
	case s.MemoryMB != 0 && (s.MemoryMB < MinMemoryMB || s.MemoryMB > MaxMemoryMB):
		return fmt.Errorf("settings: memory %d MiB is outside %d..%d", s.MemoryMB, MinMemoryMB, MaxMemoryMB)
	case s.CPUs < 0 || s.CPUs > MaxCPUs:
		return fmt.Errorf("settings: %d CPUs is outside 1..%d", s.CPUs, MaxCPUs)
	}
	if s.Pipe != "" {
		if err := transport.ValidatePipeName(s.Pipe); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
	}
	if s.MemoryLimit != "" {
		if err := ValidateMemoryLimit(s.MemoryLimit); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
	}
	if _, err := netstack.ParsePortList(s.HostGatewayPorts); err != nil {
		return fmt.Errorf("settings: host gateway ports: %w", err)
	}
	if len(s.PreviousContext) > 256 || !utf8.ValidString(s.PreviousContext) || strings.ContainsRune(s.PreviousContext, 0) {
		return errors.New("settings: previous docker context name too long or not UTF-8")
	}
	if s.CreatedDataDir != "" && (!filepath.IsAbs(s.CreatedDataDir) || len(s.CreatedDataDir) > 1024 || !utf8.ValidString(s.CreatedDataDir) || strings.ContainsRune(s.CreatedDataDir, 0)) {
		return fmt.Errorf("settings: created data dir %q must be an absolute path", s.CreatedDataDir)
	}
	if s.CAExtraFile != "" && (!filepath.IsAbs(s.CAExtraFile) || len(s.CAExtraFile) > 1024 || !utf8.ValidString(s.CAExtraFile) || strings.ContainsRune(s.CAExtraFile, 0)) {
		return fmt.Errorf("settings: CA file %q must be an absolute path", s.CAExtraFile)
	}
	if s.CAExtraSHA256 != "" && !isHexDigest(s.CAExtraSHA256) {
		return errors.New("settings: the CA file hash is not a SHA-256 in hex")
	}
	// The proxy errors never quote the URL, which may hold a password.
	if s.HTTPProxy != "" {
		if err := dockerenv.ValidateProxyURL(s.HTTPProxy); err != nil {
			return fmt.Errorf("settings: http proxy: %w", err)
		}
	}
	if s.HTTPSProxy != "" {
		if err := dockerenv.ValidateProxyURL(s.HTTPSProxy); err != nil {
			return fmt.Errorf("settings: https proxy: %w", err)
		}
	}
	if s.GUILanguage != "" && s.GUILanguage != GUILanguageAuto && !slices.Contains(GUILanguages, s.GUILanguage) {
		return fmt.Errorf("settings: GUI language %q is not %s or one of %s", s.GUILanguage, GUILanguageAuto, strings.Join(GUILanguages, ", "))
	}
	if s.NoProxy != "" {
		if err := dockerenv.ValidateNoProxy(s.NoProxy); err != nil {
			return fmt.Errorf("settings: %w", err)
		}
		if dockerenv.NormalizeNoProxy(s.NoProxy) != s.NoProxy {
			return errors.New("settings: the no-proxy list has spaces around an entry")
		}
	}
	return nil
}

// PipeName is the Docker API pipe of these settings.
func (s *Settings) PipeName() string {
	if s.Pipe == "" {
		return transport.DefaultPipeName
	}
	return s.Pipe
}

// ParseSettings decodes and validates settings.json.
func ParseSettings(b []byte) (*Settings, error) {
	var s Settings
	if err := decodeStrict(b, &s); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}

	// A settings.json from a build that shipped more languages can name one this build
	// does not have: read it as not chosen (the window asks once) instead of refusing the whole file.
	if s.GUILanguage != "" && s.GUILanguage != GUILanguageAuto && !slices.Contains(GUILanguages, s.GUILanguage) {
		s.GUILanguage = ""
	}

	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

// DiskMeta describes the data disk, in disk.json next to it.
type DiskMeta struct {
	Version   int    `json:"version"`
	SizeBytes uint64 `json:"sizeBytes"`
	BlockSize uint32 `json:"blockSize"`
	// MetadataBytes is the VHDX's host allocation right after it was created, before the
	// guest wrote anything: the free-space guard's stand-in for the VHDX metadata size
	// (overstating it is safe, see internal/spaceguard).
	MetadataBytes uint64    `json:"metadataBytes"`
	Created       time.Time `json:"created"`
}

const diskMetaVersion = 1

// Validate reports the first field out of range.
func (d *DiskMeta) Validate() error {
	switch {
	case d.Version != diskMetaVersion:
		return fmt.Errorf("disk: version %d, want %d", d.Version, diskMetaVersion)
	case d.SizeBytes < MinDiskSize || d.SizeBytes > MaxDiskSize || d.SizeBytes%(1<<20) != 0:
		return fmt.Errorf("disk: size %d out of range", d.SizeBytes)
	case d.BlockSize != 1<<20:
		return fmt.Errorf("disk: block size %d, want 1 MiB", d.BlockSize)
	case d.MetadataBytes > 1<<30:
		return fmt.Errorf("disk: metadata size %d out of range", d.MetadataBytes)
	}
	return nil
}

// ParseDiskMeta decodes and validates disk.json.
func ParseDiskMeta(b []byte) (*DiskMeta, error) {
	var d DiskMeta
	if err := decodeStrict(b, &d); err != nil {
		return nil, fmt.Errorf("disk: %w", err)
	}
	if err := d.Validate(); err != nil {
		return nil, err
	}
	return &d, nil
}

// decodeStrict decodes exactly one JSON object with known fields only.
func decodeStrict(b []byte, v any) error {
	if len(b) > maxFileSize {
		return errors.New("file too large")
	}
	if !utf8.Valid(b) {
		return errors.New("not UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

// encode renders v as indented JSON with a trailing newline.
func encode(v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// WriteFileAtomic replaces path with data: it writes a temporary file in the same
// directory, flushes it, and renames it over path, so a reader or a crash sees either
// the old or the new content. A rename that collides with a reader is retried.
func WriteFileAtomic(path string, data []byte) error { return writeFileAtomic(path, data, false) }

// writeFileAtomic is WriteFileAtomic; private gives the file a DACL for the current
// user only (on Windows) before anything is written to it.
func writeFileAtomic(path string, data []byte, private bool) error {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmp := path + ".tmp-" + hex.EncodeToString(rnd[:])
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: a new file next to the caller's path, created exclusively
	if err != nil {
		return err
	}
	if private {
		err = restrictToUser(tmp)
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = retrySharing(func() error { return os.Rename(tmp, path) })
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// MaxStateFile is the bound ReadFileBounded applies.
const MaxStateFile = maxFileSize

// ErrTooLarge is wrapped by the error of a read that hit its bound.
var ErrTooLarge = errors.New("file too large")

// ReadFileBounded reads at most maxFileSize bytes of path, retrying sharing
// violations (an atomic rename in progress).
func ReadFileBounded(path string) ([]byte, error) { return readFileLimit(path, maxFileSize) }

// ReadFileLimit is ReadFileBounded with another limit.
func ReadFileLimit(path string, limit int) ([]byte, error) { return readFileLimit(path, limit) }

// readFileLimit is ReadFileBounded with another limit.
func readFileLimit(path string, limit int) ([]byte, error) {
	var b []byte
	err := retrySharing(func() error {
		f, err := os.Open(path) //nolint:gosec // G304: reading the caller's file is this function's job; size is bounded below
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }() // read-only
		b, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
		if err == nil && len(b) > limit {
			err = fmt.Errorf("%s is larger than %d bytes: %w", path, limit, ErrTooLarge)
		}
		return err
	})
	return b, err
}

func retrySharing(fn func() error) error {
	var err error
	for i := 0; i < 50; i++ {
		if err = fn(); err == nil || !isSharingViolation(err) {
			return err
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}

// LoadState reads state.json. It returns os.ErrNotExist (wrapped) if there is none.
func LoadState(l Layout) (*State, error) {
	b, err := ReadFileBounded(l.StatePath())
	if err != nil {
		return nil, err
	}
	return ParseState(b)
}

// SaveState validates s, stamps Updated and writes state.json.
func SaveState(l Layout, s *State) error {
	s.Version = stateVersion
	s.Updated = time.Now().UTC().Truncate(time.Millisecond)
	if len(s.Error) > maxErrorLen {
		s.Error = s.Error[:maxErrorLen]
	}
	s.Error = strings.ToValidUTF8(s.Error, "?")
	if err := s.Validate(); err != nil {
		return err
	}
	b, err := encode(s)
	if err != nil {
		return err
	}
	return WriteFileAtomic(l.StatePath(), b)
}

// LoadSettings reads settings.json; os.ErrNotExist (wrapped) before the first start.
func LoadSettings(l Layout) (*Settings, error) {
	b, err := ReadFileBounded(l.SettingsPath())
	if err != nil {
		return nil, err
	}
	return ParseSettings(b)
}

// SaveSettings validates s and writes settings.json.
func SaveSettings(l Layout, s *Settings) error {
	s.Version = SettingsVersion
	if err := s.Validate(); err != nil {
		return err
	}
	b, err := encode(s)
	if err != nil {
		return err
	}
	return WriteFileAtomic(l.SettingsPath(), b)
}

// LoadDiskMeta reads disk.json; os.ErrNotExist (wrapped) if there is none.
func LoadDiskMeta(l Layout) (*DiskMeta, error) {
	b, err := ReadFileBounded(l.DiskMetaPath())
	if err != nil {
		return nil, err
	}
	return ParseDiskMeta(b)
}

func saveDiskMeta(l Layout, d *DiskMeta) error {
	d.Version = diskMetaVersion
	if err := d.Validate(); err != nil {
		return err
	}
	b, err := encode(d)
	if err != nil {
		return err
	}
	return WriteFileAtomic(l.DiskMetaPath(), b)
}
