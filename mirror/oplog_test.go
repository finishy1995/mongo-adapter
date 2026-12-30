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

func TestCrashWithBufferedWriteStopsReplay(t *testing.T) {
	cfg := testConfig()
	cfg.FlushInterval = time.Hour
	if os.Getenv("MONGO_ADAPTER_CHILD_OPLOG") == "1" && filepath.Base(os.Args[0]) == "oplog-crash-child" {
		cfg.OplogDir = "."
		v := testVerifier(t, cfg, func(context.Context, protocol.MirrorCommand) (bson.Raw, bool, error) { return count(1), true, nil })
		s := v.NewStream(nil)
		// The primary and client have received their frames. Simulate a crash
		// before the timer or either fullness threshold can commit the batch.
		s.Request(msg(7, command("insert"), false), nil)
		s.Response(msg(7, count(1), true), nil)
		if st := await(t, v, func(st Stats) bool { return st.Applied == 1 }); st.Sequence != 1 || st.Unflushed != 2 || st.Checkpoint != 0 {
			t.Fatal(st)
		}
		os.Exit(23)
	}
	cfg.OplogDir = t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashWithBufferedWriteStopsReplay$")
	child.Args[0] = "oplog-crash-child"
	child.Dir = cfg.OplogDir
	child.Env = append(os.Environ(), "MONGO_ADAPTER_CHILD_OPLOG=1")
	out, err := child.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 23 {
		t.Fatalf("child: %v %s", err, out)
	}
	for range 2 {
		v := testVerifier(t, cfg, nil)
		s := v.NewStream(nil)
		s.Request(msg(8, command("update"), false), nil)
		s.Response(msg(8, count(1), true), nil)
		v.Close()
		if st := v.Stats(); st.StopReason != "unclean_shutdown" || st.Sequence != 0 || st.Checkpoint != 0 {
			t.Fatalf("resumed a potentially incomplete journal: %+v", st)
		}
	}
}

func TestDrainAndRecoverAfterShutdown(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	// The first four pairs fill one batch. Leave the rest below the next flush
	// threshold, and verify shutdown drains them even with a long timer.
	cfg.FlushInterval = time.Hour
	cfg.FlushRecords = 8
	v := testVerifier(t, cfg, func(ctx context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		if cmd.Name == "insert" {
			return count(1), true, nil
		}
		<-ctx.Done()
		return nil, false, ctx.Err()
	})
	s := v.NewStream(nil)
	for i, name := range []string{"insert", "count", "update", "delete"} {
		s.Request(msg(int32(i+1), command(name), false), nil)
		s.Response(msg(int32(i+1), count(1), true), nil)
	}
	await(t, v, func(st Stats) bool { return st.Applied == 1 && st.Unflushed == 0 })
	s.Request(msg(5, command("insert"), false), nil)
	s.Response(msg(5, count(1), true), nil)
	if st := v.Stats(); st.Unflushed != 2 {
		t.Fatalf("expected a partially filled buffer: %+v", st)
	}
	v.Close()
	if st := v.Stats(); st.Unflushed != 0 || st.Gap || st.Pending != 4 {
		t.Fatalf("incomplete drain: %+v", st)
	}
	cfg.FlushInterval = DefaultFlushInterval
	var calls []string
	v = testVerifier(t, cfg, func(_ context.Context, cmd protocol.MirrorCommand) (bson.Raw, bool, error) {
		calls = append(calls, cmd.Name)
		return count(1), true, nil
	})
	await(t, v, func(s Stats) bool { return s.Checkpoint == 5 && s.Pending == 0 })
	submit(v.NewStream(nil), 7, command("delete"), count(1))
	got := await(t, v, func(s Stats) bool { return s.Checkpoint == 6 && s.Pending == 0 })
	v.Close()
	if got.Sequence != 6 || got.Bytes != 0 || got.Gap || !slices.Equal(calls, []string{"count", "update", "delete", "insert", "delete"}) {
		t.Fatalf("lost, repeated or reordered operations: %v %+v", calls, got)
	}
}

func TestStopObserverAndRestart(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	v := testVerifier(t, cfg, nil)
	s := v.NewStream(nil)
	// An explicit observer, separate from the relay, can still wait for
	// a stop marker to become durable before inspecting it.
	transfer(s.Request, msg(3, command("drop"), false))
	restored := &Verifier{}
	if err := v.log.restore(restored); err != nil || restored.Stats().StopReason != "unsupported_mutation" {
		t.Errorf("stop missing at notification time: %v %+v", err, restored.Stats())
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
			if err = l.append(newRecord(1, msg(1, command("update"), false), false, nil)); err != nil {
				t.Fatal(err)
			}
			if side == "target" {
				if err = l.append(newRecord(1, msg(1, count(1), true), true, nil)); err != nil {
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
				newRecord(1, msg(1, command("update"), false), false, nil),
				newRecord(1, msg(1, count(1), true), true, nil),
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

func TestRecordLoopGroupCommit(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	v, err := openVerifier(cfg, "test-target")
	if err != nil {
		t.Fatal(err)
	}
	defer v.log.db.Close()
	// Preload the writer to make batching deterministic. Include requests
	// and replies across sockets, with the replies arriving in reverse.
	reply1, reply2 := msg(1, count(1), true), msg(2, count(2), true)
	records := []record{
		newRecord(1, msg(1, command("count"), false), false, nil),
		newRecord(2, msg(2, command("find"), false), false, nil),
		newRecord(2, reply2, true, nil),
		newRecord(1, reply1, true, nil),
	}
	records[2].data[8] = 1
	var callbacks []int
	for i, e := range records {
		e.after = func() {
			callbacks = append(callbacks, i)
			// Callbacks may release their frame immediately. Even the first
			// callback must see the entire batch committed and readable.
			clear(e.wire())
			if err := v.log.db.View(func(tx *bolt.Tx) error {
				for _, bucket := range [][]byte{requestBucket, replyBucket} {
					for seq := uint64(1); seq <= 2; seq++ {
						if _, err := unpack(tx.Bucket(bucket).Get(idKey(seq))); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}
		v.enqueue(e)
	}
	v.FinishCapture()
	v.recordLoop()
	if !slices.Equal(callbacks, []int{0, 1, 2, 3}) || len(v.ready) != 1 {
		t.Fatalf("callbacks=%v wakeups=%d", callbacks, len(v.ready))
	}
	op, err := v.log.head(0)
	if err != nil || op == nil || op.seq != 1 || op.name != "count" || op.overlap || !bytes.Equal(op.reply, reply1) {
		t.Fatal("first record lost or corrupted", err)
	}
	if err := v.log.complete(1, nil); err != nil {
		t.Fatal(err)
	}
	op, err = v.log.head(0)
	if err != nil || op == nil || op.seq != 2 || op.name != "find" || !op.overlap || !bytes.Equal(op.reply, reply2) {
		t.Fatal("second record lost or corrupted", err)
	}
}

func TestFailedGroupCommitFencesEntireBatch(t *testing.T) {
	cfg := testConfig()
	cfg.OplogDir = t.TempDir()
	v, err := openVerifier(cfg, "test-target")
	if err != nil {
		t.Fatal(err)
	}
	defer v.log.db.Close()
	_, v.cancel = context.WithCancel(t.Context())
	defer v.cancel()
	called := make(chan struct{}, 2)
	for _, seq := range []uint64{1, 3} { // a missing sequence aborts the transaction
		v.enqueue(newRecord(seq, msg(1, command("count"), false), false, func() {
			called <- struct{}{}
			restored := &Verifier{}
			if err := v.log.restore(restored); err != nil || restored.Stats().StopReason != "oplog_commit" || restored.Stats().Sequence != 0 {
				t.Errorf("released partial batch or missing stop: %+v %v", restored.Stats(), err)
			}
		}))
	}
	v.FinishCapture()
	v.recordLoop()
	v.workers.Wait()
	if len(called) != 2 {
		t.Fatalf("callbacks after abort: %d", len(called))
	}
}
