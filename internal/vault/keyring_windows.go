//go:build windows

package vault

func nativeBackendName() string { return KeyringBackendWindows }
