package mcp

type Server struct{}

func (*Server) AddTool(name string) {}

func AddTool[In any](s *Server, name string, in In) {}
