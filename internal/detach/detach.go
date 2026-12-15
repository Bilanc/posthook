// Package detach starts posthook's background processes (the spool worker,
// the dashboard server) so they outlive whatever started them: an agent hook
// that returns at once, or a terminal that is closed.
package detach
