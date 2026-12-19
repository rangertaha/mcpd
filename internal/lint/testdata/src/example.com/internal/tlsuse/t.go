package tlsuse

import "crypto/tls"

func configs() []*tls.Config {
	a := &tls.Config{InsecureSkipVerify: true} // want `InsecureSkipVerify without a pin check`
	b := &tls.Config{InsecureSkipVerify: true} // mcpd:pinned: checked against the pin below
	// mcpd:pinned: the caller checks the pin
	c := &tls.Config{InsecureSkipVerify: true}
	d := &tls.Config{InsecureSkipVerify: false}
	e := &tls.Config{}
	e.InsecureSkipVerify = true // want `InsecureSkipVerify without a pin check`
	return []*tls.Config{a, b, c, d, e}
}
