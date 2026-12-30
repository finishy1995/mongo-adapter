package mirror

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"finishy1995/mongo-adapter/protocol"
	bolt "go.etcd.io/bbolt"
	"go.mongodb.org/mongo-driver/bson"
)

func await(t *testing.T, v *Verifier, check func(Stats) bool) Stats {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		s := v.Stats()
		if check(s) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("oplog checkpoint timeout: %+v", v.Stats())
	return Stats{}
}

func TestArrivalOrderAcrossStreams(t *testing.T) {
	var calls []string
	v := testVerifier(t, testConfig(), func(_ context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls = append(calls, cmd.Name)
		return count(1), true, nil
	})
	a, b := v.NewStream(nil), v.NewStream(nil)
	transfer(a.Request, msg(9, command("insert"), false))
	transfer(b.Request, msg(9, command("update"), false))
	transfer(b.Response, msg(9, count(1), true))
	if op, err := v.log.head(v.restored); op != nil || err != nil {
		t.Fatal("second acknowledgement overtook first")
	}
	transfer(a.Response, msg(9, count(1), true))
	await(t, v, func(s Stats) bool { return s.Checkpoint == 2 })
	v.Close()
	if !slices.Equal(calls, []string{"insert", "update"}) {
		t.Fatalf("order %v", calls)
	}
}

func TestRecoverAfterProcessExit(t *testing.T) {
	cfg := testConfig()
	if os.Getenv("MONGO_ADAPTER_CHILD_OPLOG") == "1" && filepath.Base(os.Args[0]) == "oplog-crash-child" {
		cfg.OplogDir = "."
		v := testVerifier(t, cfg, func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
			switch cmd.Name {
			case "count":
				<-ctx.Done()
			case "insert":
				return count(1), true, nil
			default:
				t.Error("premature write")
			}
			return nil, false, ctx.Err()
		})
		s := v.NewStream(nil)
		submit(s, 7, command("insert"), count(1))
		await(t, v, func(s Stats) bool { return s.Checkpoint == 1 })
		submit(s, 8, command("count"), count(1))
		submit(s, 9, command("update"), count(1))
		submit(s, 10, command("delete"), count(1))
		// All replies have crossed the durable response barrier. Exit the
		// process without calling Close or allowing deferred cleanup.
		os.Exit(23)
	}
	cfg.OplogDir = t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRecoverAfterProcessExit$")
	child.Args[0] = "oplog-crash-child"
	child.Dir = cfg.OplogDir
	child.Env = append(os.Environ(), "MONGO_ADAPTER_CHILD_OPLOG=1")
	out, err := child.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 23 {
		t.Fatalf("child: %v %s", err, out)
	}
	var calls []string
	v := testVerifier(t, cfg, func(_ context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls = append(calls, cmd.Name)
		return count(1), true, nil
	})
	await(t, v, func(s Stats) bool { return s.Checkpoint == 4 && s.Pending == 0 })
	submit(v.NewStream(nil), 7, command("insert"), count(1))
	got := await(t, v, func(s Stats) bool { return s.Checkpoint == 5 && s.Pending == 0 })
	v.Close()
	if got.Sequence != 5 || got.Bytes != 0 || got.Gap || !slices.Equal(calls, []string{"count", "update", "delete", "insert"}) {
		t.Fatalf("lost, repeated or reordered operations: %v %+v", calls, got)
	}
}

func TestStopBeforeUnloggedMutation(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	v := testVerifier(t, cfg, nil)
	s := v.NewStream(nil)
	// The callback releases the frame to the primary. The stop marker
	// must already be durable even without an orderly verifier shutdown.
	transfer(s.Request, msg(3, command("drop"), false))
	restored := &Verifier{}
	if err := v.log.restore(restored); err != nil || restored.Stats().StopReason != "unsupported_mutation" {
		t.Errorf("stop missing at forward time: %v %+v", err, restored.Stats())
	}
	v.Close()
	v = testVerifier(t, cfg, nil)
	defer v.Close()
	submit(v.NewStream(nil), 5, command("insert"), count(1))
	if st := v.Stats(); !st.Gap || st.StopReason != "unsupported_mutation" || st.Sequence != 0 {
		t.Fatalf("restart reopened stopped mirror: %+v", st)
	}
}

func TestUnconfirmedDispatchIsFencedOnRestart(t *testing.T) {
	for _, side := range []string{"primary", "target"} {
		t.Run(side, func(t *testing.T) {
			cfg := testConfig()
			cfg.OplogDir = t.TempDir()
			l, err := openOplog(cfg.OplogDir, cfg.Primary, "test-target")
			if err != nil {
				t.Fatal(err)
			}
			if err = l.append(record{seq: 1, frame: msg(1, command("update"), false)}); err != nil {
				t.Fatal(err)
			}
			if side == "target" {
				if err = l.append(record{seq: 1, frame: msg(1, count(1), true), reply: true, ready: time.Now()}); err != nil {
					t.Fatal(err)
				}
				if err = l.mark(dispatchKey, idKey(1)); err != nil {
					t.Fatal(err)
				}
			}
			if err = l.db.Close(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
					t.Error("unsafe write replayed")
					return nil, false, nil
				})
				submit(v.NewStream(nil), 2, command("delete"), count(1))
				v.Close()
				if stats := v.Stats(); stats.StopReason != "unconfirmed_"+side+"_write" || stats.Sequence != 1 || stats.Checkpoint != 0 {
					t.Fatalf("incorrect fence: %+v", stats)
				}
			}
		})
	}
}

func TestCloseBeforeDispatchAndResume(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	entered := make(chan struct{})
	v := testVerifier(t, cfg, func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		close(entered)
		<-ctx.Done()
		return nil, false, ctx.Err()
	})
	submit(v.NewStream(nil), 1, command("update"), count(1))
	<-entered
	v.Close()
	if v.Stats().Dropped != 0 || v.Stats().Gap {
		t.Fatal(v.Stats())
	}
	v = testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) { return count(1), true, nil })
	defer v.Close()
	await(t, v, func(s Stats) bool { return s.Matched == 1 && s.Pending == 0 })
}

func TestCursorCheckpointSurvivesRestart(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	execute := func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) {
		return batch(0, "firstBatch", 1, 2), true, nil
	}
	v := testVerifier(t, cfg, execute)
	submit(v.NewStream(nil), 1, command("find"), batch(77, "firstBatch", 1))
	await(t, v, func(s Stats) bool { return s.Checkpoint == 1 })
	v.Close()
	v = testVerifier(t, cfg, execute)
	defer v.Close()
	submit(v.NewStream(nil), 2, more(77), batch(0, "nextBatch", 2))
	await(t, v, func(s Stats) bool { return s.Matched == 1 && s.Pending == 0 && s.Bytes == 0 })
}

func TestPrivateExclusiveOplog(t *testing.T) {
	dir := t.TempDir()
	l, err := openOplog(dir, "old", "mongodb://user:private@host")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := openOplog(dir, "old", "mongodb://user:private@host"); err == nil {
		_ = other.db.Close()
		t.Fatal("second owner accepted")
	}
	if err := l.db.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := openOplog(dir, "new", "mongodb://user:private@host"); err == nil {
		_ = other.db.Close()
		t.Fatal("different deployment accepted")
	}
	path := filepath.Join(dir, "oplog.db")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("insecure file: %v %v", info, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("user:private")) {
		t.Fatal("credential data found in oplog")
	}
	p := checked([]byte{1, 2, 3})
	p[0]++
	if _, err := unpack(p); err == nil {
		t.Fatal("corrupt record accepted")
	}
}

func TestRefuseDamagedOplog(t *testing.T) {
	for _, bucket := range [][]byte{requestBucket, replyBucket} {
		t.Run(string(bucket), func(t *testing.T) {
			cfg := testConfig()
			cfg.OplogDir = t.TempDir()
			l, err := openOplog(cfg.OplogDir, cfg.Primary, "test-target")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range []record{
				{seq: 1, frame: msg(1, command("update"), false)},
				{seq: 1, frame: msg(1, count(1), true), reply: true, ready: time.Now()},
			} {
				if err := l.append(entry); err != nil {
					t.Fatal(err)
				}
			}
			if err := l.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(bucket)
				data := bytes.Clone(b.Get(idKey(1)))
				data[len(data)/2] ^= 1
				return b.Put(idKey(1), data)
			}); err != nil {
				t.Fatal(err)
			}
			if err := l.db.Close(); err != nil {
				t.Fatal(err)
			}
			v, err := openVerifier(cfg, "test-target")
			if v != nil {
				_ = v.log.db.Close()
			}
			if !errors.Is(err, errRecord) || v != nil {
				t.Fatalf("damaged log opened or replaced: %v", err)
			}
		})
	}
}
