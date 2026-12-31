//go:build darwin

package vault

func nativeBackendName() string { return KeyringBackendMacOS }
