//go:build !windows

package apps

func supplementPlatformApps(base []InstalledApp) []InstalledApp {
	return base
}
