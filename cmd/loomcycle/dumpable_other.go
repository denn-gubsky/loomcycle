//go:build !linux

package main

// markNonDumpable is Linux-only: other systems have no /proc environ to guard.
func markNonDumpable() error { return nil }
