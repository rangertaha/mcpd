package mcp

type Server struct{}

func (*Server) AddTool(name string) {}

func AddTool[In, Out any](s *Server, name string, in In, out Out) {}
