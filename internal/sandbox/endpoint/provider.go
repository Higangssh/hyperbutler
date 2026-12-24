package endpoint

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

// provider is one provider's rules. Everything that a request can choose is in them.
type provider struct {
	id     cred.Provider
	name   string // for a person
	host   string // the only one, on port 443
	port   uint16 // the endpoint's, on the gateway
	routes []route
	// headers are the names of the guest's headers that pass, besides commonHeaders, in lower
	// case. One that ends in '*' is a prefix.
	headers []string
	// answers are the same for the provider's answer, besides commonAnswers.
	answers []string
	// authorize adds the credential to a request that has none.
	authorize func(h http.Header, key, workspace string)
	// quiet are paths that a tool only tries. A refusal of one is no news.
	quiet []string
	// failure is an error in the provider's own form.
	failure func(status int, text string) []byte
	// env is what the guest gets, with its placeholder.
	env func(url string) []string
}

// route is a method and a path that pass.
type route struct {
	method, path string
	// query has the parameters that pass, each with a check of its value.
	query map[string]func(string) bool
	// model says that it costs money: it counts for the Budget.
	model bool
}

func (r *route) String() string { return r.method + " " + r.path }

var (
	commonHeaders = []string{"content-type", "content-encoding", "accept", "user-agent", "idempotency-key"}
	commonAnswers = []string{"content-type", "date", "retry-after", "retry-after-ms", "x-should-retry", "request-id", "x-request-id"}
)

// never are the headers that a guest could choose another account or another way with. None of
// them passes, whatever a provider's list says, and each has a count of its own.
var never = []string{
	"authorization", "x-api-key", "api-key", "x-goog-api-key", "cookie", "proxy-authorization",
	"openai-organization", "openai-project", "anthropic-workspace-id", "anthropic-organization-id", "x-goog-user-project",
	"x-http-method-override", "x-http-method", "x-method-override",
	"forwarded", "x-forwarded-*", "expect", "range",
	"proxy-connection", "te", "trailer", "transfer-encoding", "upgrade",
}

// expected are headers that every HTTP client sends. They are not passed on either, and are not
// worth a line in the record.
var expected = []string{"accept-encoding", "accept-language", "connection", "content-length", "host", "keep-alive", "sec-fetch-mode"}

var providers = []*provider{anthropic}

var anthropic = &provider{
	id: cred.Anthropic, name: "Anthropic", host: "api.anthropic.com", port: 8702,
	routes: []route{
		{method: http.MethodPost, path: "/v1/messages", query: map[string]func(string) bool{"beta": isTrue}, model: true},
		{method: http.MethodPost, path: "/v1/messages/count_tokens", query: map[string]func(string) bool{"beta": isTrue}},
		{method: http.MethodGet, path: "/v1/models", query: map[string]func(string) bool{"beta": isTrue, "limit": isWord, "after_id": isWord, "before_id": isWord}},
	},
	// Anthropic asks a gateway to pass the anthropic-* headers on as they are
	// (https://code.claude.com/docs/en/llm-gateway-protocol).
	headers: []string{"anthropic-*", "x-claude-code-*", "x-stainless-*"},
	answers: []string{"anthropic-ratelimit-*"},
	authorize: func(h http.Header, key, workspace string) {
		h["Authorization"] = []string{"Bearer " + key}
		if workspace != "" {
			h["Anthropic-Workspace-Id"] = []string{workspace}
		}
	},
	quiet: []string{"HEAD /api/hello"},
	failure: func(status int, text string) []byte {
		kind := "api_error"
		switch status {
		case http.StatusUnauthorized:
			kind = "authentication_error"
		case http.StatusForbidden:
			kind = "permission_error"
		case http.StatusNotFound:
			kind = "not_found_error"
		case http.StatusRequestEntityTooLarge:
			kind = "request_too_large"
		case http.StatusTooManyRequests:
			kind = "rate_limit_error"
		case http.StatusGatewayTimeout:
			kind = "timeout_error"
		case http.StatusBadRequest, http.StatusUpgradeRequired:
			kind = "invalid_request_error"
		}
		type detail struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		b, _ := json.Marshal(struct {
			Type  string `json:"type"`
			Error detail `json:"error"`
		}{"error", detail{kind, text}})
		return append(b, '\n')
	},
	env: func(url string) []string {
		return []string{"ANTHROPIC_AUTH_TOKEN=" + cred.Placeholder, "ANTHROPIC_BASE_URL=" + url, "ANTHROPIC_API_BASE=" + url}
	},
}

func providerOf(id cred.Provider) *provider {
	for _, p := range providers {
		if p.id == id {
			return p
		}
	}
	return nil
}

// Host returns the host that a provider's credential goes to, or "" for an unknown provider.
func Host(id cred.Provider) string {
	if p := providerOf(id); p != nil {
		return p.host
	}
	return ""
}

// Sets reports whether a provider's credential sets a variable in the guest.
func Sets(id cred.Provider, variable string) bool {
	p := providerOf(id)
	return p != nil && slices.ContainsFunc(p.env(""), func(e string) bool { return strings.HasPrefix(e, variable+"=") })
}

func isTrue(v string) bool { return v == "true" }

// isWord takes the numbers and IDs of a list's pages.
func isWord(v string) bool {
	if v == "" || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; !isAlnum(c) && c != '_' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// find compares a request with the table. target is the request target as the guest sent it, not
// what Go made of it: with a whole URL there, Go takes the host from it. What passes is exactly one
// entry, and query is built here from the parameters that pass.
func (p *provider) find(method, target string) (_ *route, query string) {
	path, rest, _ := strings.Cut(target, "?")
	for i := range p.routes {
		r := &p.routes[i]
		if r.method != method || r.path != path {
			continue
		}
		var out []string
		var seen []string
		for rest != "" {
			var pair string
			pair, rest, _ = strings.Cut(rest, "&")
			k, v, _ := strings.Cut(pair, "=")
			if ok := r.query[k]; ok != nil && ok(v) && !slices.Contains(seen, k) {
				seen = append(seen, k)
				out = append(out, k+"="+v)
			}
		}
		return r, strings.Join(out, "&")
	}
	return nil, ""
}

// match finds a lower-case header name in lists, and returns the entry that has it. A name with
// something other than letters, digits and hyphens matches nothing: some servers read '_' as '-'.
func match(name string, lists ...[]string) string {
	for i := 0; i < len(name); i++ {
		if !isAlnum(name[i]) && name[i] != '-' {
			return ""
		}
	}
	for _, l := range lists {
		for _, e := range l {
			if pre, ok := strings.CutSuffix(e, "*"); e == name || ok && len(name) > len(pre) && strings.HasPrefix(name, pre) {
				return e
			}
		}
	}
	return ""
}

// request builds the headers that go to the provider, without a credential, and tells drop of
// every name that does not pass. known says that the name is one of never.
func (p *provider) request(guest http.Header, drop func(name string, known bool)) http.Header {
	named := map[string]bool{} // in Connection, which makes them the guest's hop's own
	for _, v := range guest["Connection"] {
		for n := range strings.SplitSeq(v, ",") {
			named[strings.ToLower(strings.TrimSpace(n))] = true
		}
	}
	out := http.Header{}
	for k, v := range guest {
		name := strings.ToLower(k)
		switch e := match(name, never); {
		case e != "":
			drop(e, true)
		case match(name, expected) != "":
		case !named[name] && match(name, commonHeaders, p.headers) != "":
			out[http.CanonicalHeaderKey(name)] = slices.Clone(v)
		default:
			drop(name, false)
		}
	}
	if out["User-Agent"] == nil {
		out["User-Agent"] = []string{""} // or Go sends one of its own
	}
	out["Accept-Encoding"] = []string{"identity"} // a compressed answer cannot be searched
	return out
}

// answer copies the headers of the provider's answer that pass, and tells found of each that has
// the key.
func (p *provider) answer(dst, from http.Header, key string, found func()) {
	low := strings.ToLower(key)
	for k, v := range from {
		name := strings.ToLower(k)
		if match(name, commonAnswers, p.answers) == "" {
			// Its value stays here, whatever it has.
			continue
		}
		if strings.Contains(name, low) || slices.ContainsFunc(v, func(s string) bool { return strings.Contains(s, key) }) {
			found()
			continue
		}
		dst[http.CanonicalHeaderKey(name)] = slices.Clone(v)
	}
}
