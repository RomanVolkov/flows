//go:build !darwin

package main

func requestDesktopNotificationPermission()                {}
func showDesktopNotification(string, string, string, bool) {}
