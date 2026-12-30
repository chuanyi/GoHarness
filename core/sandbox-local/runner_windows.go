//go:build windows

package sandboxlocal

// Windows ACL restricted-token runner (dsh sandbox-windows-acl port).
// Invoked from the parent process as `go-harness confine --workspace <dir>
// --mode <mode> -- <argv...>`. Three steps:
//
//   1. Build a WRITE_RESTRICTED primary token via CreateRestrictedToken —
//      logon SID + Everyone always present; workspace-write additionally
//      grants the per-workspace standing SID and a per-call private temp
//      SID. The restricting SIDs list has `attributes=0` per the Win32
//      contract (mandatory-only SIDs).
//
//   2. Build a KILL_ON_JOB_CLOSE job so the runner's death kills the child
//      tree (background-job cleanup parity with dsh).
//
//   3. Spawn the child under the restricted token via CreateProcessAsUserW
//      with the runner's stdio inherited (see spawnWithToken).
//
// Boundary parity with dsh (documented): reads are unrestricted; writes
// to Everyone-writable targets stay writable (partial enforcement); the
// workspace ACE grant is a standing DACL edit on the workspace directory
// (idempotent within one process; a re-grant merges existing allow ACEs,
// never replaces them).

import (
	"fmt"
	"hash/fnv"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modAdvapi32                = windows.NewLazySystemDLL("advapi32.dll")
	procCreateRestrictedToken  = modAdvapi32.NewProc("CreateRestrictedToken")
	procConvertStringSidToSidW = modAdvapi32.NewProc("ConvertStringSidToSidW")
	procGetNamedSecurityInfoW  = modAdvapi32.NewProc("GetNamedSecurityInfoW")
	procSetNamedSecurityInfoW  = modAdvapi32.NewProc("SetNamedSecurityInfoW")
	procGetLengthSid           = modAdvapi32.NewProc("GetLengthSid")
)

// Win32 constants (CreateRestrictedToken flags / token access / ACE layout).
const (
	tokenAllAccess            = 0xF01FF
	restrictedDisableMaxPriv  = 0x1
	restrictedWriteRestricted = 0x8
	tokenGroupsClass          = 2
	seGroupEnabled            = 0x4
	seGroupLogonID            = 0xC0000000
	daclSecurityInformation   = 0x4
	seFileObject              = 1
	objectInheritAce          = 0x1
	containerInheritAce       = 0x2
	genericRead               = 0x80000000
	genericWrite              = 0x40000000
	genericExecute            = 0x20000000
	accessAllowedAceType      = 0x0

	// CreateProcessAsUserW creation flag.
	createSuspended = 0x4
)

// aclView is the stable ACL header layout (x/sys keeps the fields private).
type aclView struct {
	revision byte
	sbz1     byte
	size     uint16
	count    uint16
	sbz2     uint16
}

// aceHeader is the stable ACE header layout.
type aceHeader struct {
	aceType  byte
	aceFlags byte
	aceSize  uint16
}

// RunConfine is the confine subcommand entry (dispatched from main before
// boot). Returns the child's exit code.
func RunConfine(args []string) int {
	code, err := runConfine(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "windows-acl-run: %v\n", err)
		return 127
	}
	return code
}

func runConfine(args []string) (int, error) {
	workspace, mode := "", ""
	var argv []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--workspace":
			if i+1 < len(args) {
				i++
				workspace = args[i]
			}
		case "--mode":
			if i+1 < len(args) {
				i++
				mode = args[i]
			}
		case "--":
			argv = args[i+1:]
			i = len(args)
		default:
			return 127, fmt.Errorf("unknown argument %q", args[i])
		}
	}
	if workspace == "" || len(argv) == 0 {
		return 127, fmt.Errorf("usage: confine --workspace <dir> --mode <mode> -- <argv...>")
	}
	if mode != "read-only" && mode != "workspace-write" {
		return 127, fmt.Errorf("mode must be read-only or workspace-write")
	}
	absWorkspace, err := filepath.Abs(workspace)
	if err != nil {
		return 127, fmt.Errorf("workspace: %w", err)
	}

	// 1. 受限令牌：logon SID + Everyone 保底；workspace-write 追加工作区
	// 写入 SID 与本次调用的私有临时 SID。
	var tempDir string
	if mode == "workspace-write" {
		tempDir, err = os.MkdirTemp("", "goharness-confine-")
		if err != nil {
			return 127, fmt.Errorf("temp dir: %w", err)
		}
		defer func() { _ = os.RemoveAll(tempDir) }()
	}
	token, err := restrictedToken(absWorkspace, tempDir, mode)
	if err != nil {
		return 127, err
	}
	defer func() { _ = windows.CloseHandle(windows.Handle(token)) }()

	if tempDir != "" {
		// TMP/TEMP 重写到私有临时目录（bwrap --tmpfs /tmp 语义）。
		_ = os.Setenv("TMP", tempDir)
		_ = os.Setenv("TEMP", tempDir)
	}

	// 2. KILL_ON_JOB_CLOSE job：runner 死亡则子树死亡。
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 127, fmt.Errorf("job object: %w", err)
	}
	defer func() { _ = windows.CloseHandle(job) }()
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 127, fmt.Errorf("job limit: %w", err)
	}

	// 3. 受限令牌下挂起创建子进程（CreateProcessAsUserW，stdio 继承透传；
	// 管道由非受限父进程创建，子进程写入不受 WRITE_RESTRICTED 影响）。
	proc, err := spawnWithToken(windows.Handle(token), argv, absWorkspace)
	if err != nil {
		return 127, fmt.Errorf("spawn: %w", err)
	}
	defer func() { _ = windows.CloseHandle(proc.Process) }()
	defer func() { _ = windows.CloseHandle(proc.Thread) }()
	if err = windows.AssignProcessToJobObject(job, proc.Process); err != nil {
		_ = windows.TerminateProcess(proc.Process, 127)
		return 127, fmt.Errorf("job assignment: %w", err)
	}
	// Resume only once the job owns the child, so no user code ever runs
	// outside the kill-on-close job.
	if _, err = windows.ResumeThread(proc.Thread); err != nil {
		_ = windows.TerminateProcess(proc.Process, 127)
		return 127, fmt.Errorf("resume: %w", err)
	}
	wait, err := windows.WaitForSingleObject(proc.Process, windows.INFINITE)
	if err != nil || wait != windows.WAIT_OBJECT_0 {
		return 127, fmt.Errorf("wait: %w", err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(proc.Process, &code); err != nil {
		return 127, fmt.Errorf("exit code: %w", err)
	}
	return int(code), nil
}

// spawnWithToken creates one process under a restricted token, SUSPENDED:
// the caller assigns it to the job, then resumes it (dsh win32-process
// spawnInheritedJobProcess):
//
//   - CreateProcessAsUserW: a restricted copy of the caller's own primary
//     token needs no SeAssignPrimaryToken. (CreateProcessWithTokenW goes
//     through seclogon, which cannot pass the runner's stdio through.)
//   - The runner's std handles are passed via STARTF_USESTDHANDLES with
//     handle inheritance on, so output flows straight to the caller's pipes.
//   - No CREATE_NO_WINDOW / CREATE_NEW_CONSOLE: under the restriction such
//     children die in DLL initialization (STATUS_DLL_INIT_FAILED,
//     0xC0000142). The child shares the runner's console instead.
func spawnWithToken(hToken windows.Handle, argv []string, cwd string) (windows.ProcessInformation, error) {
	if len(argv) == 0 {
		return windows.ProcessInformation{}, fmt.Errorf("empty argv")
	}
	cmdLine, err := windows.UTF16PtrFromString(buildCommandLine(argv))
	if err != nil {
		return windows.ProcessInformation{}, fmt.Errorf("command line utf16: %w", err)
	}
	cwdPtr, err := windows.UTF16PtrFromString(cwd)
	if err != nil {
		return windows.ProcessInformation{}, fmt.Errorf("cwd utf16: %w", err)
	}

	std := [3]windows.Handle{}
	for i, which := range []uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE, windows.STD_ERROR_HANDLE} {
		h, _ := windows.GetStdHandle(which)
		if h == windows.InvalidHandle {
			h = 0
		}
		if h != 0 {
			// Best effort: a console handle or one that is already
			// inheritable needs no change.
			_ = windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT)
		}
		std[i] = h
	}
	si := windows.StartupInfo{
		Cb:         uint32(unsafe.Sizeof(windows.StartupInfo{})),
		Flags:      windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW,
		ShowWindow: windows.SW_HIDE,
		StdInput:   std[0],
		StdOutput:  std[1],
		StdErr:     std[2],
	}
	var pi windows.ProcessInformation
	// lpEnvironment NULL: the child inherits the runner's environment,
	// whose TMP/TEMP runConfine already rewrote.
	if err := windows.CreateProcessAsUser(windows.Token(hToken), nil, cmdLine, nil, nil, true,
		createSuspended, nil, cwdPtr, &si, &pi); err != nil {
		return windows.ProcessInformation{}, fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	return pi, nil
}

// buildCommandLine quotes argv for CreateProcess (a lone argument is
// passed verbatim so a caller-built command line survives unchanged).
func buildCommandLine(argv []string) string {
	if len(argv) == 1 {
		return argv[0]
	}
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = windows.EscapeArg(a)
	}
	return strings.Join(quoted, " ")
}

// restrictedToken builds the WRITE_RESTRICTED primary token for one
// invocation. workspace-write grants the workspace standing SID and the
// per-call temp SID first (grant failures fail the invocation — never run
// unconfined).
func restrictedToken(workspace, tempDir, mode string) (syscall.Token, error) {
	var cur windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), tokenAllAccess, &cur); err != nil {
		return 0, fmt.Errorf("open token: %w", err)
	}
	defer func() { _ = cur.Close() }()
	// Restrict the process token itself, not a DuplicateTokenEx copy: only
	// a direct child of the caller's primary token may be passed to
	// CreateProcessAsUserW without SeAssignPrimaryTokenPrivilege (a copy
	// has its own TokenId → ERROR_PRIVILEGE_NOT_HELD).

	logon, err := logonSid(cur)
	if err != nil {
		return 0, err
	}
	everyone, err := sidFromString("S-1-1-0")
	if err != nil {
		return 0, err
	}
	restricting := []windows.SIDAndAttributes{
		{Sid: logon, Attributes: 0},
		{Sid: everyone, Attributes: 0},
	}
	// The default-DACL grantee: the workspace SID under workspace-write,
	// Everyone under read-only (dsh parity).
	daclSid := everyone
	if mode == "workspace-write" {
		ws := workspaceSidOf(workspace)
		daclSid = ws
		if err := grantWrite(workspace, ws); err != nil {
			return 0, fmt.Errorf("workspace grant: %w", err)
		}
		tempSid, err := sidFromString(fmt.Sprintf("S-1-4-%d", rand.Uint32()))
		if err != nil {
			return 0, err
		}
		if err := grantWrite(tempDir, tempSid); err != nil {
			return 0, fmt.Errorf("temp grant: %w", err)
		}
		restricting = append(restricting,
			windows.SIDAndAttributes{Sid: ws, Attributes: 0},
			windows.SIDAndAttributes{Sid: tempSid, Attributes: 0})
	}

	var newToken windows.Token
	r1, _, callErr := procCreateRestrictedToken.Call(
		uintptr(cur),
		uintptr(restrictedDisableMaxPriv|restrictedWriteRestricted),
		0, 0, // SidsToDisable
		0, 0, // PrivilegesToDelete
		uintptr(len(restricting)),
		uintptr(unsafe.Pointer(&restricting[0])),
		uintptr(unsafe.Pointer(&newToken)),
	)
	if r1 == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken: %v", callErr)
	}
	if err := grantDefaultDacl(newToken, daclSid); err != nil {
		_ = newToken.Close()
		return 0, err
	}
	return syscall.Token(newToken), nil
}

// grantDefaultDacl adds a full-access ACE for one restricting SID to the
// token's default DACL (dsh setTokenDefaultDaclGrant). Objects the child
// creates without an explicit descriptor — notably the anonymous pipes a
// shell makes for `a | b` — get this DACL; left as is it names no
// restricting SID, the WRITE_RESTRICTED second pass refuses the child's
// own pipe, and every piped grandchild fails with "Access is denied".
func grantDefaultDacl(tok windows.Token, sid *windows.SID) error {
	var n uint32
	_ = windows.GetTokenInformation(tok, windows.TokenDefaultDacl, nil, 0, &n)
	if n == 0 {
		return fmt.Errorf("TokenDefaultDacl size query failed")
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(tok, windows.TokenDefaultDacl, &buf[0], n, &n); err != nil {
		return fmt.Errorf("GetTokenInformation(TokenDefaultDacl): %w", err)
	}
	current := *(**windows.ACL)(unsafe.Pointer(&buf[0]))
	if current == nil {
		return fmt.Errorf("token carries no default DACL to extend")
	}
	merged, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{
		AccessPermissions: windows.GENERIC_ALL,
		AccessMode:        windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}}, current)
	if err != nil {
		return fmt.Errorf("default DACL merge: %w", err)
	}
	// TOKEN_DEFAULT_DACL is exactly one PACL; SetTokenInformation copies it.
	info := merged
	if err := windows.SetTokenInformation(tok, windows.TokenDefaultDacl,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return fmt.Errorf("SetTokenInformation(TokenDefaultDacl): %w", err)
	}
	return nil
}

// logonSid extracts the token's logon SID (SE_GROUP_LOGON_ID group).
func logonSid(tok windows.Token) (*windows.SID, error) {
	var size uint32
	if err := windows.GetTokenInformation(tok, tokenGroupsClass, nil, 0, &size); err != nil && err != syscall.ERROR_INSUFFICIENT_BUFFER {
		return nil, fmt.Errorf("token groups size: %w", err)
	}
	buf := make([]byte, size)
	if err := windows.GetTokenInformation(tok, tokenGroupsClass, &buf[0], size, &size); err != nil {
		return nil, fmt.Errorf("token groups: %w", err)
	}
	groups := (*windows.Tokengroups)(unsafe.Pointer(&buf[0]))
	for _, g := range groups.AllGroups() {
		if g.Attributes&seGroupLogonID != 0 {
			return sidCopy(g.Sid)
		}
	}
	return nil, fmt.Errorf("no logon SID in token")
}

// sidCopy clones one SID (token group SIDs alias the token buffer).
func sidCopy(sid *windows.SID) (*windows.SID, error) {
	r1, _, callErr := procGetLengthSid.Call(uintptr(unsafe.Pointer(sid)))
	if r1 == 0 {
		return nil, fmt.Errorf("GetLengthSid: %v", callErr)
	}
	raw := make([]byte, int(r1))
	copy(raw, unsafe.Slice((*byte)(unsafe.Pointer(sid)), int(r1)))
	return (*windows.SID)(unsafe.Pointer(&raw[0])), nil
}

func sidFromString(s string) (*windows.SID, error) {
	u, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return nil, err
	}
	var sid *windows.SID
	r1, _, callErr := procConvertStringSidToSidW.Call(uintptr(unsafe.Pointer(u)), uintptr(unsafe.Pointer(&sid)))
	if r1 == 0 {
		return nil, fmt.Errorf("ConvertStringSidToSid(%s): %v", s, callErr)
	}
	return sid, nil
}

// workspaceSidOf derives the deterministic per-workspace write SID
// (S-1-4-<fnv32a>), mirroring dsh's per-workspace identity.
func workspaceSidOf(workspace string) *windows.SID {
	path := strings.ToLower(filepath.Clean(workspace))
	h := fnv.New32a()
	h.Write([]byte(path))
	sid, err := sidFromString(fmt.Sprintf("S-1-4-%d", h.Sum32()))
	if err != nil {
		panic(err) // 固定格式字符串不可能失败
	}
	return sid
}

// grantWrite idempotently grants one SID Modify access on a directory:
// existing allow ACEs are re-emitted verbatim plus the new entry, so a
// re-grant merges instead of replacing the DACL (dsh standing-ACE skip).
func grantWrite(path string, sid *windows.SID) error {
	entries, err := existingAllowEntries(path)
	if err != nil {
		return err
	}
	sidClone, err := sidCopy(sid)
	if err != nil {
		return err
	}
	entries = append(entries, windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.ACCESS_MASK(genericRead | genericWrite | genericExecute),
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       objectInheritAce | containerInheritAce,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
			TrusteeValue: windows.TrusteeValueFromSID(sidClone),
		},
	})
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return fmt.Errorf("ACLFromEntries: %w", err)
	}
	u, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	r1, _, callErr := procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(u)),
		seFileObject,
		daclSecurityInformation,
		0, 0, // owner, group
		uintptr(unsafe.Pointer(acl)),
		0, // sacl
	)
	if r1 != 0 {
		return fmt.Errorf("SetNamedSecurityInfo(%s): %v", path, callErr)
	}
	return nil
}

// existingAllowEntries re-emits a directory's current allow ACEs as
// EXPLICIT_ACCESS entries (verbatim mask/flags; deny and audit entries are
// dropped — the grant target is a workspace directory, not a hardened
// policy surface).
func existingAllowEntries(path string) ([]windows.EXPLICIT_ACCESS, error) {
	u, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var (
		owner, group *windows.SID
		dacl         *windows.ACL
	)
	r1, _, callErr := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(u)),
		seFileObject,
		daclSecurityInformation,
		uintptr(unsafe.Pointer(&owner)),
		uintptr(unsafe.Pointer(&group)),
		uintptr(unsafe.Pointer(&dacl)),
		0, 0,
	)
	if r1 != 0 {
		return nil, fmt.Errorf("GetNamedSecurityInfo(%s): %v", path, callErr)
	}
	if dacl == nil {
		return nil, nil // NULL DACL：从空表重建
	}
	view := (*aclView)(unsafe.Pointer(dacl))
	raw := unsafe.Slice((*byte)(unsafe.Pointer(dacl)), int(view.size))
	const aclHeaderSize = 8 // {byte,byte,uint16,uint16,uint16}，无填充
	entries := make([]windows.EXPLICIT_ACCESS, 0, view.count)
	offset := uint32(aclHeaderSize)
	for i := uint16(0); i < view.count; i++ {
		if offset+4 > uint32(len(raw)) {
			break
		}
		h := (*aceHeader)(unsafe.Pointer(&raw[offset]))
		if offset+uint32(h.aceSize) > uint32(len(raw)) {
			break
		}
		offset += uint32(h.aceSize)
		if h.aceType != accessAllowedAceType {
			continue
		}
		// ACCESS_ALLOWED_ACE 布局：header(4) + Mask(4) + SID。
		mask := *(*uint32)(unsafe.Pointer(&raw[offset-uint32(h.aceSize)+4]))
		sidPtr := (*windows.SID)(unsafe.Pointer(&raw[offset-uint32(h.aceSize)+8]))
		sidClone, err := sidCopy(sidPtr)
		if err != nil {
			continue
		}
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: windows.ACCESS_MASK(mask),
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       uint32(h.aceFlags),
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sidClone),
			},
		})
	}
	return entries, nil
}
