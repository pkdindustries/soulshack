//go:build !unix

package main

// hideLaunchEnv is a no-op where the process cannot replace its own image in place.
// SOULSHACK_* variables are still unset in-process by bot.NewSystem, which stops tool
// subprocesses inheriting them.
func hideLaunchEnv() error { return nil }
