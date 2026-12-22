package task

import (
	"regexp"
	"slices"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/redact"
)

// maxKeptCommand is where RedactCommand stops keeping arguments, so that its result always
// fits a Record: maxCommand less a redact.Mark for each argument.
const maxKeptCommand = maxCommand - MaxArgs*len(redact.Mark)

var (
	flagRE = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	keyRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	// docker login's flags for the password and the user, as redact knows them.
	loginRE = regexp.MustCompile(`^-[pu]`)
	// --key VALUE is a secret only if VALUE looks like one: it is as often a file's name.
	keyFlagRE = regexp.MustCompile(`(?i)^-{0,2}(?:k|key)$`)
	keyLikeRE = regexp.MustCompile(`^[A-Za-z0-9_-]{20,}$`)
	// curl's USER:PASSWORD, as an argument of its own, in one with its flag, and in a line for
	// a shell.
	userFlagRE = regexp.MustCompile(`^(?:-[uU]|--(?:proxy-)?user)$`)
	userArgRE  = regexp.MustCompile(`^((?:-[uU]=?|--(?:proxy-)?user=)[^\s:]*:)(?s:.+)$`)
	userLineRE = regexp.MustCompile(`((?:^|[\s"'(;&|])(?:-[uU]|--(?:proxy-)?user)[ \t=]*["']?[^\s:"']*:)[^\s"']+`)
)

// RedactCommand returns a command as it may be stored and shown: every argument redacted as
// `hyperbutler diagnose` does, and the whole value where a flag or a variable names a secret,
// in --flag VALUE, --flag=VALUE and NAME=VALUE. So are the password in curl's -u USER:PASSWORD
// and the value of --key if it looks like a key. It is a net, not a guarantee.
func RedactCommand(command []string) []string {
	login := slices.ContainsFunc(command, func(a string) bool { return strings.EqualFold(a, "login") })
	out := make([]string, len(command))
	size, secret := 0, false
	for i, a := range command {
		s := redactArg(strings.ToValidUTF8(a, "\uFFFD"))
		short := login && loginRE.MatchString(a)
		if short && len(a) > 2 {
			s = a[:2] + redact.Mark
		}
		if i > 0 && userFlagRE.MatchString(command[i-1]) {
			if user, password, _ := strings.Cut(s, ":"); password != "" {
				s = user + ":" + redact.Mark
			}
		}
		if i > 0 && keyFlagRE.MatchString(command[i-1]) && keyLikeRE.MatchString(a) {
			s = redact.Mark
		}
		if secret || size+len(s) > maxKeptCommand {
			s = redact.Mark
		}
		size += len(s)
		out[i] = s
		// By the argument as it was: one taken for a secret can be a flag that names the next.
		secret = short && len(a) == 2 || flagRE.MatchString(a) && redact.IsSecretKey(a)
	}
	return out
}

// redactArg leaves out all that follows a NAME= that names a secret, or a -uUSER:. redact.String
// takes a value to end at a space.
func redactArg(a string) string {
	for at := 0; ; {
		n := strings.IndexByte(a[at:], '=')
		if n < 0 || !keyRE.MatchString(a[at:at+n]) {
			a = userArgRE.ReplaceAllString(redact.String(a), "${1}"+redact.Mark)
			return userLineRE.ReplaceAllString(a, "${1}"+redact.Mark)
		}
		if name := a[at : at+n]; redact.IsSecretKey(name) || keyFlagRE.MatchString(name) && keyLikeRE.MatchString(a[at+n+1:]) {
			return a[:at+n+1] + redact.Mark
		}
		at += n + 1
	}
}
