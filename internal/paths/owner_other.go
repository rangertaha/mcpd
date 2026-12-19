//go:build !unix

package paths

// ownerUID is not available here: no check.
func ownerUID(string) (int, bool) { return 0, false }
