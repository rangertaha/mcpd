package server

import "example.com/go-sdk/mcp"

// tool is the wrapper.
//
//mcpd:toolwrapper
func tool(s *mcp.Server, name string) {
	mcp.AddTool(s, name, struct{}{}, 0)
}

func register(s *mcp.Server) {
	tool(s, "fine")
	mcp.AddTool(s, "skips", 1, 2)              // want `register tools with the //mcpd:toolwrapper function`
	mcp.AddTool[int, int](s, "explicit", 1, 2) // want `register tools with the //mcpd:toolwrapper function`
	s.AddTool("skips too")                     // want `register tools with the //mcpd:toolwrapper function`
	add := s.AddTool                           // want `register tools with the //mcpd:toolwrapper function`
	add("through a method value")
	f := mcp.AddTool[string, string] // want `register tools with the //mcpd:toolwrapper function`
	f(s, "through a function value", "", "")
}
