//go:build windows

package main

// lockFileExclusive is a no-op: search grounding, its only user, is off on Windows.
func lockFileExclusive(string) (func(), error) {
	return func() {}, nil
}
