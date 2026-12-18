// Package filelock is the lock one of posthook's background processes holds
// on a file for as long as it runs, so that there is only ever one of it: the
// spool worker on worker.lock, and on Windows the sync loop on sync.lock.
// The process writes its id at the start of the file; the lock leaves that
// readable, so whoever finds the file locked can tell which process to stop.
package filelock
