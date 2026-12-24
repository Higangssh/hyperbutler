//go:build windows

package manager

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/sandbox/egress"
	"github.com/Higangssh/hyperbutler/internal/sandbox/endpoint"
)

// Sessions that an AI client makes over MCP (ADR 0014, phase 5). The client gets them through
// `hyperbutler mcp`, whose flags are the user's. It sees no other session, and neither it nor a
// script can bring what is in them into the project: that takes a person at a console.

// Caller marks a request that `hyperbutler mcp` makes for its client.
type Caller struct {
	// Server is that process, by a random ID of 32 hex digits. The model requests of all sessions
	// that it makes count together.
	Server string `json:"server"`
	// Folders are the ones that the user listed. A project is one of them, never one below.
	Folders []string `json:"folders"`
}

// maxMCPSessions leaves the user two of the four.
const maxMCPSessions = 2

// clientOps are the requests that a Caller may make.
var clientOps = []Op{OpList, OpTaskRun, OpTaskStart, OpTaskGet, OpTaskOutput, OpTaskStop, OpTaskRecord, OpDiff}

var serverID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// admit checks a Caller's request before anything is done for it.
func (m *Manager) admit(req *Request) error {
	switch {
	case !serverID.MatchString(req.MCP.Server):
		return errors.New("a bad request: no server ID")
	case !slices.Contains(clientOps, req.Op):
		return fmt.Errorf("an MCP client may not ask for %q", req.Op)
	case req.LargeOK || len(req.Include) > 0 || req.AcceptJobBound:
		return errors.New("an MCP client may not choose this")
	case req.Op == OpList:
		return nil
	case req.Op == OpTaskRun && (req.Name != "" || req.Mode != string(egress.Locked) && req.Mode != string(egress.Dev)):
		return errors.New("an MCP client may not choose this") // a name that is taken would tell of the user's sessions
	case req.Op == OpTaskRun:
		// By its name first: to open any path that a client names would be a way to have this
		// computer sign in to a server of the client's choice (\\server\share).
		if !slices.ContainsFunc(req.MCP.Folders, func(f string) bool { return strings.EqualFold(filepath.Clean(f), filepath.Clean(req.Dir)) }) {
			return errors.New("that folder is not one of those that the user listed with --allow-sandbox; name it as it is listed")
		}
		at, id, err := openFolder(req.Dir)
		if err != nil {
			return fmt.Errorf("open the folder: %w", err)
		}
		// Where it really is: a junction on the way can lead elsewhere later.
		req.Dir, req.dirID = at, id
		return nil
	}
	s, err := m.find(req.Name)
	if err != nil {
		return err
	}
	if !s.madeFor(listed(req.MCP)) {
		return fmt.Errorf("%w: %s", ErrNoSession, req.Name) // what else there is, is not the client's business
	}
	return nil
}

// madeFor reports whether an MCP client made the session, from a folder with one of these IDs that
// is still in its place: what is shown of a change is a comparison with that folder.
func (s *sess) madeFor(ids []string) bool {
	if !s.rec.MCP || !slices.Contains(ids, s.rec.DirID) {
		return false
	}
	_, id, err := openFolder(s.rec.Dir)
	return err == nil && id == s.rec.DirID
}

// listed returns the IDs of the caller's folders. One that is not there has none.
func listed(c *Caller) []string {
	var ids []string
	for _, f := range c.Folders {
		if _, id, err := openFolder(f); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// openFolder returns where a folder is, with every link and junction followed, and an ID that no
// other folder has.
func openFolder(path string) (at, id string, err error) {
	at, id, err = identify(path)
	if err != nil {
		return "", "", err
	}
	// Without its prefix, Windows reads some names in another way.
	if _, again, err := identify(at); err != nil || again != id {
		return "", "", errors.New("Windows does not find it by its own name again")
	}
	return at, id, nil
}

func identify(path string) (at, id string, err error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", "", err
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var about windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &about); err != nil {
		return "", "", err
	}
	if about.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return "", "", errors.New("it is not a folder")
	}
	var info struct { // FILE_ID_INFO, which Windows wants aligned
		volume uint64
		file   [16]byte
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return "", "", fmt.Errorf("its file system does not say which folder it is: %w", err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", "", err
	}
	if int(n) >= len(buf) {
		return "", "", errors.New("its path is too long")
	}
	at = windows.UTF16ToString(buf[:n])
	if rest, ok := strings.CutPrefix(at, `\\?\UNC\`); ok {
		at = `\\` + rest
	} else {
		at = strings.TrimPrefix(at, `\\?\`)
	}
	return at, fmt.Sprintf("%016x-%s", info.volume, hex.EncodeToString(info.file[:])), nil
}

// clientList is list for a Caller.
func (m *Manager) clientList(c *Caller) Reply {
	ids := listed(c)
	r := m.list()
	r.Sessions = slices.DeleteFunc(r.Sessions, func(i Info) bool {
		s, err := m.find(i.Name)
		return err != nil || !s.madeFor(ids)
	})
	return r
}

// roomForClient refuses one more session for MCP clients. The caller holds m.mu.
func (m *Manager) roomForClient() error {
	n := 0
	for _, s := range m.sessions {
		if s.rec.MCP {
			n++
		}
	}
	switch {
	case n >= maxMCPSessions:
		return fmt.Errorf("MCP clients have %d sessions already, which is the most; the user has to look at one and remove it: `hyperbutler sandbox ls`", n)
	case len(m.sessions) >= MaxSlot:
		return fmt.Errorf("the user has %d sessions already, which is the most, and has to remove one: `hyperbutler sandbox ls`", len(m.sessions))
	}
	return nil
}

// budgetOf returns the model requests that all sessions of a Caller share. The count is only in
// this manager, which can end once no session runs. If one of the caller's sessions is from before
// that, nobody knows the count, and a new one takes the user: a client can remove no session.
func (m *Manager) budgetOf(c *Caller, limit int64) (*endpoint.Budget, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.budgets[c.Server]
	if b == nil {
		for _, s := range m.sessions {
			if s.rec.Server == c.Server {
				return nil, fmt.Errorf("the sandbox manager has ended since this MCP server made %s, and with it the count of its model requests; the user has to restart the MCP client, or run `hyperbutler sandbox rm %s`", s.rec.Name, s.rec.Name)
			}
		}
		b = endpoint.NewBudget(limit)
		if m.budgets == nil {
			m.budgets = map[string]*endpoint.Budget{}
		}
		m.budgets[c.Server] = b
	}
	return b, nil
}

// providerHosts are kept out of the network of an MCP client's session, whatever the user's flags
// say: with a key of its own, an attacker could have the project uploaded there.
func providerHosts() []held {
	var out []held
	for _, h := range egress.ProviderHosts() {
		out = append(out, held{host: h})
	}
	return out
}

// needsPerson is the answer to an apply or commits for an MCP client's session that nobody has
// confirmed at a console. command is what to run there, without the session's name.
func (s *sess) needsPerson(command, args string) error {
	return fmt.Errorf("an MCP client handed this work over, not a person, so its result comes into the project only after a yes at a console; run `hyperbutler sandbox %s %s%s` in one", command, s.rec.Name, args)
}
