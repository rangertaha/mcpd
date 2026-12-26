package runtime

import (
	neturl "net/url"
	"strings"
)

// RedactURL hides what a URL may carry that is secret: user info, query
// values, and path segments that look like tokens (hosted MCP endpoints
// often put the key in the path). Agents and logs see this form.
func RedactURL(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil {
		return "(unparsable URL)"
	}
	if u.User != nil {
		u.User = neturl.User("redacted")
	}
	if u.Path != "" {
		segs := strings.Split(u.Path, "/")
		changed := false
		for i, seg := range segs {
			if tokenLike(seg) {
				segs[i], changed = "redacted", true
			}
		}
		if changed {
			u.Path, u.RawPath = strings.Join(segs, "/"), ""
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			q[k] = []string{"redacted"}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// tokenLike says whether a path segment looks like a key rather than a
// name: long, and mixing letters with digits.
func tokenLike(seg string) bool {
	if len(seg) < 16 {
		return false
	}
	var letter, digit bool
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			digit = true
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			letter = true
		case r == '-' || r == '_' || r == '.' || r == '~':
		default:
			return false
		}
	}
	return letter && digit
}
