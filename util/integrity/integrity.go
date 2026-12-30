// Package integrity reports whether the process runs below Medium
// integrity. Windows starts an executable whose file carries a Low
// mandatory label (inherited, e.g., from a directory dsh's ACL sandbox
// labeled as a workspace) at Low integrity; such a process cannot write
// to the home directory or %TEMP%, so every log, checkpoint and storage
// write fails with "Access is denied".
package integrity

// mediumRID is SECURITY_MANDATORY_MEDIUM_RID (S-1-16-8192).
const mediumRID = 0x2000

// BelowMedium reports whether the current process integrity level is
// below Medium, with the level's RID (0 when it cannot be read).
func BelowMedium() (bool, uint32) {
	rid, ok := processRID()
	return ok && rid < mediumRID, rid
}
