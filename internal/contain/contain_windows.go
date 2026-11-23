//go:build windows

package contain

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// sysTree is the Job Object holding the whole tree. The handle is not
// inheritable and is set KILL_ON_JOB_CLOSE, so the tree dies with the worker.
type sysTree struct{ job windows.Handle }

// assignProcess is AssignProcessToJobObject; a test forces it to fail.
var assignProcess = windows.AssignProcessToJobObject

// startContained creates the process suspended in a new process group,
// assigns it to a fresh KILL_ON_JOB_CLOSE Job Object, journals it while it is
// still suspended, then resumes its main thread. Any failure terminates the
// process unresumed: it never runs an instruction outside the job.
//
// Resume (assumption A5): os/exec closes the thread handle CreateProcess
// returns, so the main thread is found with a Toolhelp32 thread snapshot
// (documented APIs, no cgo). The pid cannot be reused meanwhile: os.Process
// holds the process handle.
func startContained(cmd *exec.Cmd, ready func(pid int, leaderStart int64) error) (sysTree, error) {
	job, err := newKillOnCloseJob()
	if err != nil {
		return sysTree{}, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return sysTree{}, err
	}
	pid := uint32(cmd.Process.Pid)
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		_ = cmd.Process.Kill() // TerminateProcess through os.Process's own handle
		_ = cmd.Wait()
		windows.CloseHandle(job)
		return sysTree{}, fmt.Errorf("contain: open process: %w", err)
	}
	defer windows.CloseHandle(h)
	err = assignProcess(job, h)
	if err != nil {
		err = fmt.Errorf("contain: assign to job object: %w", err)
	}
	if err == nil {
		var created, exited, kernel, user windows.Filetime
		if err = windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err == nil {
			err = ready(int(pid), int64(created.HighDateTime)<<32|int64(created.LowDateTime))
		}
	}
	if err == nil {
		err = resumeMainThread(pid)
	}
	if err != nil {
		_ = windows.TerminateProcess(h, 1)
		_ = cmd.Wait()
		windows.CloseHandle(job) // kills anything already in the job
		return sysTree{}, err
	}
	return sysTree{job: job}, nil
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("contain: create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, fmt.Errorf("contain: set KILL_ON_JOB_CLOSE: %w", err)
	}
	return job, nil
}

// resumeMainThread resumes the threads of pid; a process created suspended
// has exactly one.
func resumeMainThread(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("contain: thread snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	te := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	resumed := 0
	for err = windows.Thread32First(snap, &te); err == nil; err = windows.Thread32Next(snap, &te) {
		if te.OwnerProcessID != pid {
			continue
		}
		th, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, te.ThreadID)
		if err != nil {
			return fmt.Errorf("contain: open thread: %w", err)
		}
		_, err = windows.ResumeThread(th)
		windows.CloseHandle(th)
		if err != nil {
			return fmt.Errorf("contain: resume thread: %w", err)
		}
		resumed++
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return fmt.Errorf("contain: thread walk: %w", err)
	}
	if resumed == 0 {
		return fmt.Errorf("contain: no thread found for pid %d", pid)
	}
	return nil
}

// Windows has no polite signal: both are TerminateJobObject (exit code 1).
func (t sysTree) signal(bool) { _ = windows.TerminateJobObject(t.job, 1) }

// jobAccounting is JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobAccounting struct {
	TotalUserTime, TotalKernelTime                       int64
	ThisPeriodTotalUserTime, ThisPeriodTotalKernelTime   int64
	TotalPageFaultCount, TotalProcesses, ActiveProcesses uint32
	TotalTerminatedProcesses                             uint32
}

// alive reports whether the job still has an active process. A failed query
// counts as empty: release then closes the handle, which kills the job.
func (t sysTree) alive() bool {
	var a jobAccounting
	err := windows.QueryInformationJobObject(t.job, windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&a)), uint32(unsafe.Sizeof(a)), nil)
	return err == nil && a.ActiveProcesses > 0
}

func (t sysTree) release() { windows.CloseHandle(t.job) }

func exitOf(st *os.ProcessState) Exit { return Exit{Code: st.ExitCode()} }

// sweepNative does nothing on Windows: the Job Object died with the worker's
// handle (KILL_ON_JOB_CLOSE).
func sweepNative(Entry) error { return nil }
