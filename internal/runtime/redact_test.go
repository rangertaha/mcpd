package runtime

import (
	"strings"
	"testing"
)

// Keys in the path of a hosted MCP endpoint are hidden; plain names stay.
func TestRedactURLPathTokens(t *testing.T) {
	got := RedactURL("https://mcp.example.com/api/v1/s/9fK2xQ7pLm4Zt8RwYb3N/mcp?k=1")
	if strings.Contains(got, "9fK2xQ7pLm4Zt8RwYb3N") || !strings.Contains(got, "/api/v1/s/redacted/mcp") {
		t.Fatalf("%s", got)
	}
	if got := RedactURL("https://mcp.example.com/servers/github-enterprise/mcp"); got != "https://mcp.example.com/servers/github-enterprise/mcp" {
		t.Fatalf("plain path changed: %s", got)
	}
	if got := RedactURL("https://u:p@h/x?a=1"); got != "https://redacted@h/x?a=redacted" {
		t.Fatalf("user info or query kept: %s", got)
	}
}
