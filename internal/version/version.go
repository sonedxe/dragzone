// Package version holds the application version reported to peers and UIs.
package version

// Version is the DragZone release version. It is a variable (not a constant)
// so release/QA builds can override it at link time:
//
//	go build -ldflags "-X dragzone/internal/version.Version=0.2.1"
var Version = "0.2.0"

// ProtocolVersion is the DZP protocol version (mirrors proto.Version).
const ProtocolVersion = 1
