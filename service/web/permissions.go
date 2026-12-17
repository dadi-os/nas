package web

import (
	"fmt"
	"sort"
)

// Permission settings a workspace policy can give a permission. A permission the policy does
// not name stays denied: headless Chromium has nowhere to ask, so nothing is ever prompted.
const (
	PermissionGranted = "granted"
	PermissionDenied  = "denied"
)

// permissionNames are the Chromium permission types (CDP Browser.PermissionType) a policy may
// name.
var permissionNames = map[string]bool{
	"ar": true, "audioCapture": true, "automaticFullscreen": true, "backgroundFetch": true, "backgroundSync": true,
	"cameraPanTiltZoom": true, "capturedSurfaceControl": true, "clipboardReadWrite": true,
	"clipboardSanitizedWrite": true, "displayCapture": true, "durableStorage": true, "geolocation": true,
	"handTracking": true, "idleDetection": true, "keyboardLock": true, "localFonts": true, "midi": true,
	"midiSysex": true, "nfc": true, "notifications": true, "paymentHandler": true, "periodicBackgroundSync": true,
	"pointerLock": true, "protectedMediaIdentifier": true, "sensors": true, "smartCard": true,
	"speakerSelection": true, "storageAccess": true, "videoCapture": true, "vr": true, "wakeLockScreen": true,
	"wakeLockSystem": true, "webAppInstallation": true, "webPrinting": true, "windowManagement": true,
}

// validatePermissions rejects an unknown permission name or setting.
func validatePermissions(policy map[string]string) error {
	names := make([]string, 0, len(policy))
	for name := range policy {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !permissionNames[name] {
			return fmt.Errorf("permission %q is not a known permission", name)
		}
		if s := policy[name]; s != PermissionGranted && s != PermissionDenied {
			return fmt.Errorf("permission %q setting %q must be granted or denied", name, s)
		}
	}
	return nil
}
