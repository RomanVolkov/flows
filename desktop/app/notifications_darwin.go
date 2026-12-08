//go:build darwin && cgo

package main

/*
#cgo LDFLAGS: -framework Foundation -framework AppKit -framework UserNotifications
#include <stdlib.h>
void flows_notifications_request_permission(void);
void flows_notifications_show(const char *title, const char *body, const char *deep_link, int sound);
*/
import "C"

import (
	"unsafe"
)

func requestDesktopNotificationPermission() {
	C.flows_notifications_request_permission()
}

func showDesktopNotification(title, body, deepLink string, sound bool) {
	cTitle := C.CString(title)
	cBody := C.CString(body)
	cLink := C.CString(deepLink)
	defer C.free(unsafe.Pointer(cTitle))
	defer C.free(unsafe.Pointer(cBody))
	defer C.free(unsafe.Pointer(cLink))
	var enabled C.int
	if sound {
		enabled = 1
	}
	C.flows_notifications_show(cTitle, cBody, cLink, enabled)
}
