package k8scon

import "testing"

func FuzzParse(f *testing.F) {
	for _, s := range []string{"web-0", "svc/api", "deploy/x", "pod/", "a/b/c", "8080:80", "0:http", "0.0.0.0:1:2", "::", "[::1]:80:80"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if r, err := ParsePodRef(s, "ns", ""); err == nil {
			if r.Name == "" || (r.Kind != "pod" && r.Kind != "svc" && r.Kind != "deploy") {
				t.Fatalf("pod ref %q: %+v", s, r)
			}
			_ = r.String()
		}
		if p, err := ParsePort(s); err == nil {
			if p.Local < 0 || p.Local > 65535 || p.Remote == "" || p.Bind == "" {
				t.Fatalf("port %q: %+v", s, p)
			}
		}
	})
}
