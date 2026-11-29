package testutil

import (
	"github.com/lrstanley/girc"
)

// NewMockIRCClient creates a minimal disconnected girc.Client for IRC unit tests.
func NewMockIRCClient() *girc.Client {
	return girc.New(girc.Config{
		Server: "mock.server",
		Port:   6667,
		Nick:   "testbot",
		User:   "testbot",
		Name:   "Test Bot",
	})
}
