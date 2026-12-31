//go:build linux

package vault

func nativeBackendName() string { return KeyringBackendLinux }
