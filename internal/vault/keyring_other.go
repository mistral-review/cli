//go:build !darwin && !windows && !linux

package vault

func nativeBackendName() string { return "keyring" }
