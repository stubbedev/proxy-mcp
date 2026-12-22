//go:build !darwin

package proxy

import "net"

// launchd is darwin-only: elsewhere there is nothing to adopt, so buildListener
// falls through to systemd/self-bind.
func launchdListener() net.Listener { return nil }
