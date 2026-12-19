//go:build windows

package winpath

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func resolveReparsePointOS(path string) (string, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnresolvableReparsePoint, err)
	}
	handle, err := windows.CreateFile(
		pathPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return "", fmt.Errorf("%w: open reparse point: %w", ErrUnresolvableReparsePoint, err)
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	buf := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var bytesReturned uint32
	if err := windows.DeviceIoControl(
		handle,
		windows.FSCTL_GET_REPARSE_POINT,
		nil,
		0,
		&buf[0],
		uint32(len(buf)),
		&bytesReturned,
		nil,
	); err != nil {
		return "", fmt.Errorf("%w: FSCTL_GET_REPARSE_POINT: %w", ErrUnresolvableReparsePoint, err)
	}
	return parseReparseDataBuffer(buf[:bytesReturned])
}
