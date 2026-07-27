package main

import (
	"fmt"
	"syscall"
)

// MinFreeMB is the headroom the archiver refuses to dip below. Without a guard,
// a full volume is only discovered when git fails partway through, which leaves
// a half-cloned mirror and a confusing error.
const defaultMinFreeMB = 2048

// diskFreeMB reports free space on the filesystem holding path, in MiB.
func diskFreeMB(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	// Bavail is blocks available to unprivileged users, which is the number that
	// actually matters to us.
	return int64(st.Bavail) * int64(st.Bsize) / (1024 * 1024), nil
}

// checkDiskSpace refuses to start a run when the volume is nearly full.
// Returning an error here is deliberate: it is better to fail the run cleanly,
// with the archive from last week intact, than to fill the disk.
func checkDiskSpace(path string, minFreeMB int) error {
	if minFreeMB <= 0 {
		return nil
	}
	free, err := diskFreeMB(path)
	if err != nil {
		// Can't tell -- don't block the backup over it.
		warnf("could not determine free space on %s: %v", path, err)
		return nil
	}
	if free < int64(minFreeMB) {
		return fmt.Errorf("only %d MB free on %s, below MIN_FREE_MB=%d; refusing to start",
			free, path, minFreeMB)
	}
	return nil
}

// warnIfLowDisk reports shrinking headroom mid-run without stopping it.
func warnIfLowDisk(path string, minFreeMB int) {
	if minFreeMB <= 0 {
		return
	}
	if free, err := diskFreeMB(path); err == nil && free < int64(minFreeMB)*2 {
		warnf("free space on %s is down to %d MB", path, free)
	}
}
