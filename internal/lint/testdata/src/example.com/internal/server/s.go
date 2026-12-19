package server

import "example.com/go-sdk/mcp"

// tool is the wrapper.
//
//mcpd:toolwrapper
func tool(s *mcp.Server, name string) {
	mcp.AddTool(s, name, struct{}{})
}

func register(s *mcp.Server) {
	tool(s, "fine")
	mcp.AddTool(s, "skips", 1) // want `register tools with the //mcpd:toolwrapper function`
	s.AddTool("skips too")     // want `register tools with the //mcpd:toolwrapper function`
}
