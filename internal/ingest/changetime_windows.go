//go:build windows

package ingest

import (
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileBasicInfo is the system's FILE_BASIC_INFO: four times, each a count of
// 100-nanosecond steps since the year 1601, and the file's attributes.
type fileBasicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	FileAttributes uint32
	_              uint32 // the system's structure is padded to 8 bytes
}

// The size the system expects, checked when this file is compiled.
var _ [40]byte = [unsafe.Sizeof(fileBasicInfo{})]byte{}

// changedAt is when a file last changed; see the darwin file. Windows keeps
// a change time beside the three times it shows. Like the status change time
// elsewhere, it moves when the content is written and when the file is
// renamed, and setting the modification time moves it too. That matters
// more here than elsewhere: an ordinary copy on Windows gives the new file
// the modification time of the original.
//
// The change time is not in what os.Lstat returns, so the file is opened to
// ask for it. It is opened for its attributes only, which reads nothing,
// succeeds whoever else has the file open, and stops nobody from writing,
// renaming or deleting it meanwhile. ok is false when the file cannot be
// opened, and on a file system that keeps no change time (FAT, some network
// shares), which answers with zero.
func changedAt(path string, info os.FileInfo) (at time.Time, ok bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return time.Time{}, false
	}
	// FILE_FLAG_OPEN_REPARSE_POINT: the file under this name, as Lstat sees
	// it, and not what a link there points at.
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return time.Time{}, false
	}
	defer windows.CloseHandle(h)

	var basic fileBasicInfo
	err = windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)))
	if err != nil || basic.ChangeTime <= 0 {
		return time.Time{}, false
	}
	changed := windows.Filetime{
		LowDateTime:  uint32(basic.ChangeTime),
		HighDateTime: uint32(basic.ChangeTime >> 32),
	}
	at = time.Unix(0, changed.Nanoseconds())
	if modified := info.ModTime(); modified.After(at) {
		at = modified
	}
	return at, true
}
