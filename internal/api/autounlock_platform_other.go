//go:build !windows

package api

// dpapiSupported — на других платформах фразу держит менеджер служб.
func dpapiSupported() bool { return false }
