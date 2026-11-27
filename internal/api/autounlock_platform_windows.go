//go:build windows

package api

// dpapiSupported — Windows умеет держать секрет за ключом машины.
func dpapiSupported() bool { return true }
