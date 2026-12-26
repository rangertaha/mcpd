package cli

import "io"

type Command struct {
	Writer    io.Writer
	ErrWriter io.Writer
}

func (c *Command) Root() *Command { return c }
