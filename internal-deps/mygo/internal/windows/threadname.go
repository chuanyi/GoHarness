//go:build windows && (amd64 || arm64)

package windows

import (
	"fmt"
	"sync"
)

const threadNameException = 0x406d1388

// Install before COM or the first window. A native component can raise the
// Visual Studio thread naming exception even while Go is exiting. Both hooks
// live for the executable lifetime (not suitable for an unloadable DLL).
// Never enter Go, allocate, or follow a name pointer from either callback.
//
// The leaf routines read EXCEPTION_RECORD.NumberParameters at 24 and the
// packed THREADNAME_INFO at 32 (DWORD type, padding, pointer, DWORD id,
// DWORD reserved). Accept the documented three pointer slots and the six
// slot variant observed on Windows 10; never inspect the extra slots.
// Only resume a continuable notification with a plausible shape. There is
// no way to authenticate a sender using exactly the same record.
func threadNameHandlerAddress() uintptr

var threadNameCallback = threadNameHandlerAddress()

var installThreadNameHandler = sync.OnceValue(func() error {
	return registerThreadNameHandlers(func(name string, args ...uintptr) (uintptr, error) {
		p := kernel32.NewProc(name)
		if err := p.Find(); err != nil {
			return 0, err
		}
		h, _, err := p.Call(args...)
		if h == 0 {
			// These APIs do not promise a meaningful GetLastError.
			return 0, fmt.Errorf("%s returned zero (last error: %v)", name, err)
		}
		return h, nil
	})
})

// Windows also dispatches continue handlers after a successful exception
// handler. Precede Go's fatal lastcontinuehandler before enabling our VEH.
// A continue handler alone cannot handle a raise without a surrounding SEH.
// Cache failures too: never stack registrations after a failed rollback.
func registerThreadNameHandlers(call func(string, ...uintptr) (uintptr, error)) error {
	h, err := call("AddVectoredContinueHandler", 1, threadNameCallback)
	if err != nil {
		return fmt.Errorf("mygo: thread-name continue handler: %w", err)
	}
	if _, err = call("AddVectoredExceptionHandler", 1, threadNameCallback); err != nil {
		if _, undo := call("RemoveVectoredContinueHandler", h); undo != nil {
			return fmt.Errorf("mygo: thread-name exception handler: %w (continue handler still installed: %v)", err, undo)
		}
		return fmt.Errorf("mygo: thread-name exception handler: %w", err)
	}
	return nil
}
