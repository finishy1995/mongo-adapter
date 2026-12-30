package mirror

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"
	"go.mongodb.org/mongo-driver/bson"
)

// Even loss of the earlier capture marker cannot permit a duplicate mutation
// when the range reservation remains. No listener or real database is needed.
func TestWindowDispatchFence(t *testing.T) {
	cfg := splitConfig(t)
	v, err := openVerifier(cfg, "test-target")
	if err != nil {
		t.Fatal(err)
	}
	if v.log.covers(0) || !v.log.covers(1) || !v.log.covers(^uint64(0)) {
		t.Fatal("unprotected range")
	}
	if err := v.log.endCapture(1); err == nil {
		t.Fatal("cleared fence before checkpoint")
	}
	if err := v.log.mark(captureKey, nil); err != nil {
		t.Fatal(err)
	}
	if err := v.log.db.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := testVerifier(t, cfg, nil)
	defer restarted.Close()
	if st := restarted.Stats(); !st.Gap || st.StopReason != "unclean_shutdown" || restarted.log.covers(1) {
		t.Fatal(st)
	}
}

func TestCrashAfterTargetBeforeProgressFlush(t *testing.T) {
	cfg := splitConfig(t)
	cfg.FlushInterval = time.Hour
	cfg.FlushRecords = 2
	if os.Getenv("MONGO_ADAPTER_WINDOW_CHILD") == "1" && filepath.Base(os.Args[0]) == "window-child" {
		cfg.OplogDir = "."
		release := make(chan struct{})
		v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
			<-release
			return count(1), true, nil
		})
		s := v.NewStream(nil)
		s.Request(msg(1, command("update"), false), nil)
		s.Response(msg(1, count(1), true), nil)
		await(t, v, func(st Stats) bool { return st.Unflushed == 0 })
		close(release)
		st := await(t, v, func(st Stats) bool { return st.Applied == 1 })
		if st.Matched != 1 || st.Checkpoint != 0 {
			t.Fatal(st)
		}
		os.Exit(23)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashAfterTargetBeforeProgressFlush$")
	child.Args[0] = "window-child"
	child.Dir = cfg.OplogDir
	child.Env = append(os.Environ(), "MONGO_ADAPTER_WINDOW_CHILD=1")
	out, err := child.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 23 {
		t.Fatalf("child %v %s", err, out)
	}
	v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
		t.Error("replayed a write that was already sent to the target")
		return count(1), true, nil
	})
	defer v.Close()
	if st := v.Stats(); !st.Gap || st.StopReason != "unclean_shutdown" || st.Pending != 1 || st.Checkpoint != 0 {
		t.Fatal(st)
	}
}
