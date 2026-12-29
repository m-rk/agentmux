//go:build !linux

package session

import "fmt"

// Repair is only for the health check's systemd unit; launchd hosts have none.
func Repair(string) bool {
	fmt.Println("session repair needs systemd")
	return false
}
