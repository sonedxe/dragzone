package main

// bundledReleaseNotes contains the "What's new" text shipped with this build
// for the running version, shown in Settings → About. The update dialog uses
// the notes of the newer release fetched from GitHub instead.
var bundledReleaseNotes = map[string]string{
	"0.2.0": `DragZone 0.2.0

New
• Transfer history is saved on this device (history.json) and restored when you reopen DragZone — the Recent list no longer starts empty.
• Clear finished transfers with the new Clear button next to "Open download folder".
• One-click updates: DragZone checks GitHub Releases, downloads the new version, verifies its SHA-256 against the release checksums, installs it and restarts itself.
• Automatic update checks can be switched off in Settings → About & updates.
• Dropped folders are compressed to a ZIP archive automatically and sent like any other file.
• macOS build is now universal (Apple Silicon + Intel in one app).

Fixed
• "Show" in Recent now selects the exact file in Windows Explorer instead of only opening the Documents folder (Finder behaves the same as before).
• Re-offering an already completed transfer after a restart is acknowledged as complete without asking again or writing a duplicate.

Privacy
• Update checks are the only external request: they contact GitHub Releases and send no account, telemetry or file data.`,
}
