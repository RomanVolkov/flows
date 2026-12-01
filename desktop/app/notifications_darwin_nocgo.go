//go:build darwin && !cgo

package main

func requestDesktopNotificationPermission()                {}
func showDesktopNotification(string, string, string, bool) {}
