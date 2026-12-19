package runtime

import (
	neturl "net/url"
	"regexp"
)

// RedactURL hides what a URL may carry that is secret: user info and
// query values. Agents and logs see this form.
func RedactURL(raw string) string {
	u, err := neturl.Parse(raw)
	if err != nil {
		return "(unparsable URL)"
	}
	if u.User != nil {
		u.User = neturl.User("redacted")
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
