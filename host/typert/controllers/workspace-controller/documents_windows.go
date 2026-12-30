//go:build windows

package workspacecontroller

import "golang.org/x/sys/windows"

// platformDocumentsDirectory resolves the user's Documents folder (dsh reads
// [Environment]::GetFolderPath(MyDocuments) through PowerShell).
func platformDocumentsDirectory() (string, error) {
	return windows.KnownFolderPath(windows.FOLDERID_Documents, windows.KF_FLAG_DONT_VERIFY)
}
