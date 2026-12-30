package npu

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWorkerOwnerExit(t *testing.T) {
	const ownerFlag = "LLMGW_TEST_NPU_OWNER"
	if os.Getenv(ownerFlag) == "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "--host", loopback, "--port", "0")
		cmd.Env = append(os.Environ(), "LLMGW_TEST_NATIVE_CHILD="+Snapdragon, "LLAMA_API_KEY=test")
		pid, _, err := startServer(t.Context(), cmd)
		if err != nil {
			t.Fatal(err)
		}

		fmt.Println(pid)
		io.Copy(io.Discard, os.Stdin)
		return
	}

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	owner := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerOwnerExit$")
	owner.Env = append(os.Environ(), ownerFlag+"=1")
	input, err := owner.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}

	defer input.Close()
	output, err := owner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}

	defer owner.Wait()
	defer owner.Process.Kill()
	var pid uint32
	if _, err := fmt.Fscanln(output, &pid); err != nil {
		t.Fatalf("read worker PID: %v", err)
	}

	worker, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		t.Fatal(err)
	}

	defer windows.CloseHandle(worker)
	if state, err := windows.WaitForSingleObject(worker, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("worker not running before owner exit: %d, %v", state, err)
	}

	if err := owner.Process.Kill(); err != nil {
		t.Fatal(err)
	}

	const shutdownLimit = 5 * time.Second
	state, err := windows.WaitForSingleObject(worker, uint32(shutdownLimit.Milliseconds()))
	if err != nil || state != windows.WAIT_OBJECT_0 {
		windows.TerminateProcess(worker, 1)
		t.Fatalf("worker survived forced owner exit: %d, %v", state, err)
	}
}
