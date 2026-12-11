package privatefile

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// CheckSameVolume verifies the filesystem identity of two open handles.
func CheckSameVolume(anchor, file *os.File) error {
	var a, b windows.ByHandleFileInformation
	if err := errors.Join(windows.GetFileInformationByHandle(windows.Handle(anchor.Fd()), &a),
		windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &b)); err != nil {
		return err
	}
	if a.VolumeSerialNumber != b.VolumeSerialNumber {
		return errSiblingVolume
	}
	return nil
}
