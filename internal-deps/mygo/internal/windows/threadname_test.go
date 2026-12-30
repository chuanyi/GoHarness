//go:build windows && (amd64 || arm64)

package windows

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/egoist/mygo/internal/platform"
)

type threadNameExceptionRecord struct {
	Code, Flags     uint32
	Record, Address uintptr
	Count           uint32
	Information     [15]uintptr
}

type threadNameExceptionPointers struct {
	Record  *threadNameExceptionRecord
	Context uintptr
}

func callThreadNameHandler(r *threadNameExceptionRecord) uintptr {
	p := threadNameExceptionPointers{Record: r}
	result, _, _ := syscall.SyscallN(threadNameCallback, uintptr(unsafe.Pointer(&p)))
	return result
}

func TestThreadNameDispatch(t *testing.T) {
	const key = "MYGO_THREAD_NAME_CHILD"
	if mode := os.Getenv(key); mode != "" {
		runtime.LockOSThread()
		if mode == "failure" {
			original := theBackend
			failure := errors.New("registration failed")
			calls := 0
			installThreadNameHandler = sync.OnceValue(func() error { calls++; return failure })
			b := &Backend{name: "original"}
			for range 2 {
				if err := b.Init(nil, platform.AppOptions{Name: "changed"}); !errors.Is(err, failure) || theBackend != original || b.name != "original" || calls != 1 {
					t.Fatalf("unexpected state after failed registration: %v, calls %d, name %q", err, calls, b.name)
				}
			}
			return
		}
		errs := make(chan error, 16)
		for range cap(errs) {
			go func() { errs <- installThreadNameHandler() }()
		}
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Fatal(err)
			}
		}
		if err := installThreadNameHandler(); err != nil {
			t.Fatal(err)
		}
		if mode == "static" {
			hwnd := createWindow(0, "STATIC", "", 0, 0, 0, 0, 0, 0)
			if hwnd == 0 {
				t.Fatal("STATIC")
			}
			if ok, _, err := procDestroyWindow.Call(hwnd); ok == 0 {
				t.Fatal(err)
			}
			return
		}
		name := [2]byte{'x', 0}
		info := [6]uintptr{0x1000, uintptr(unsafe.Pointer(&name[0])), 0xffffffff}
		code, flags, count := uintptr(threadNameException), uintptr(0), uintptr(3)
		switch mode {
		case "six":
			count = 6
			info[0] |= 0x7ffe00000000
		case "access":
			code = 0xc0000005
		case "other":
			code = 0xe0424242
		case "noncontinuable":
			flags = 1
		case "malformed":
			info[0]++
		case "normal":
		default:
			t.Fatal(mode)
		}
		println("dispatching")
		kernel32.NewProc("RaiseException").Call(code, flags, count, uintptr(unsafe.Pointer(&info[0])))
		runtime.KeepAlive(&name)
		return
	}
	for _, tc := range []struct{ mode, want string }{
		{"failure", ""}, {"normal", ""}, {"six", ""}, {"static", ""}, {"static", ""},
		{"access", "Exception 0xc0000005"},
		{"other", "Exception 0xe0424242"}, {"noncontinuable", "Exception 0x406d1388"}, {"malformed", "Exception 0x406d1388"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestThreadNameDispatch$")
			cmd.Env = append(os.Environ(), key+"="+tc.mode)
			out, err := cmd.CombinedOutput()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
			} else if err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || !strings.Contains(string(out), "dispatching") || !strings.Contains(string(out), tc.want) {
				t.Fatalf("expected Go fatal %s, got %v: %s", tc.want, err, out)
			}
		})
	}
}

func TestThreadNameFilter(t *testing.T) {
	valid := threadNameExceptionRecord{Code: threadNameException, Count: 3, Information: [15]uintptr{0x1000, 1, 0xffffffff}}
	if unsafe.Offsetof(valid.Information) != 32 || unsafe.Offsetof(valid.Count) != 24 {
		t.Fatal("EXCEPTION_RECORD layout")
	}
	if int32(callThreadNameHandler(&valid)) != -1 {
		t.Fatal("valid notification")
	}
	for _, code := range []uint32{0xc0000005, 0xc000001d, 0xe06d7363} {
		r := valid
		r.Code = code
		if callThreadNameHandler(&r) != 0 {
			t.Fatalf("swallowed %#x", code)
		}
	}
	for _, change := range []func(*threadNameExceptionRecord){
		func(r *threadNameExceptionRecord) { r.Flags = 1 },
		func(r *threadNameExceptionRecord) { r.Flags = 2 },
		func(r *threadNameExceptionRecord) { r.Count = 2 },
		func(r *threadNameExceptionRecord) { r.Count = 4 },
		func(r *threadNameExceptionRecord) { r.Information[0]++ },
		func(r *threadNameExceptionRecord) { r.Information[1] = 0 },
		func(r *threadNameExceptionRecord) { r.Information[2] = 0 },
		func(r *threadNameExceptionRecord) { r.Information[2] |= 1 << 32 },
	} {
		r := valid
		change(&r)
		if callThreadNameHandler(&r) != 0 {
			t.Fatalf("swallowed %+v", r)
		}
	}
}

func TestThreadNameRegistration(t *testing.T) {
	failure := errors.New("injected")
	for _, stage := range []int{1, 2, 3} {
		n := 0
		err := registerThreadNameHandlers(func(name string, args ...uintptr) (uintptr, error) {
			n++
			if name != []string{"AddVectoredContinueHandler", "AddVectoredExceptionHandler", "RemoveVectoredContinueHandler"}[n-1] {
				t.Fatal(name)
			}
			if n == 3 && args[0] != 42 {
				t.Fatal("wrong rollback handle")
			}
			if n == stage || n == 2 {
				return 0, failure
			}
			return 42, nil
		})
		if !errors.Is(err, failure) || stage == 1 && n != 1 || stage != 1 && n != 3 || strings.Contains(err.Error(), "still installed") != (stage == 3) {
			t.Fatalf("stage %d calls %d err %v", stage, n, err)
		}
	}
}
