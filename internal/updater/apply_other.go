//go:build !darwin && !windows

package updater

// InstallabilityCheck reports that automatic installation is unsupported here.
func InstallabilityCheck() error { return ErrUnsupported }

// Apply is not supported on this platform.
func Apply(info *UpdateInfo, zipPath, workDir string, progress func(phase string)) error {
	return ErrUnsupported
}

// CleanupLeftovers is a no-op on this platform.
func CleanupLeftovers() {}
