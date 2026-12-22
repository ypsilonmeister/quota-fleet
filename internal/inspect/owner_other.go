//go:build !linux

package inspect

func checkDatabase(string) error { return fail("unsupported_platform") }
