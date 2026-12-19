package runtime

import (
	neturl "net/url"
	"regexp"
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

var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)

// redactedError is an error whose text has its URLs redacted; it still
// unwraps to the original, for errors.Is.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactErr redacts every URL in err's text. A remote MCP server's URL
// can hold an API key in its query, and HTTP errors print the URL whole.
func redactErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	red := urlInText.ReplaceAllStringFunc(msg, RedactURL)
	if red == msg {
		return err
	}
	return &redactedError{msg: red, err: err}
}
