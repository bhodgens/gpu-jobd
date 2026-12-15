package e2e_test

// shellquote_e2e_test.go pins the incident job 326 fix end to end: the
// scheduler must hand the transport a POSIX-quoted command line whose
// remote re-parse reproduces the submitted argv exactly. The old
// strings.Join(j.Command, " ") produced `bash -lc echo hello world` —
// the remote shell ran only `bash -lc echo` (script truncated to its
// first word) and the job exited 0 looking successful (fake exit 0).
// The assertions here read the exact command string recorded by
// transport.Fake for a launched job.

import (
	"context"
	"testing"

	"gpu-jobd/internal/store"
)

// submitAndLaunch creates a queued job with the given argv, admits it,
// polls once (PollOnce performs the transport launch), and returns the
// exact command string the Fake recorded on host h1.
func submitAndLaunch(t *testing.T, r *rig, key string, argv []string, gpus int) string {
	t.Helper()
	now := int64(1_700_000_000)
	id, err := r.st.CreateJob(store.Job{
		IdempotencyKey: key,
		Queue:          "gpu",
		Req:            store.Requirements{GPUs: gpus},
		Command:        argv,
		Submitter:      "sq-e2e",
		State:          "queued",
		QueuedAt:       now,
		CreatedAt:      now,
	})
	if err != nil {
		t.Fatalf("CreateJob(%s): %v", key, err)
	}
	if !admit(t, r, now)[id] {
		t.Fatalf("job %d (%s) not admitted", id, key)
	}
	if err := r.sched.PollOnce(context.Background(), now+1); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	launched := r.tp.Launched("h1")
	if len(launched) == 0 {
		t.Fatalf("Fake recorded no launches on h1 for job %d", id)
	}
	return launched[len(launched)-1]
}

func TestE2EBashLCScriptNotTruncated(t *testing.T) {
	r := newRig(t)

	// The production incident shape: a multi-word bash -lc script.
	got := submitAndLaunch(t, r, "sq-bashlc",
		[]string{"bash", "-lc", "echo hello world"}, 1)
	want := "bash -lc 'echo hello world'"
	if got != want {
		t.Fatalf("remote command = %q, want %q (bare join truncated the -lc script to its first word)", got, want)
	}
	// Guard against regressions back to the join shape explicitly: the
	// truncated form must NOT appear.
	if got == "bash -lc echo hello world" {
		t.Fatal("remote command is the unquoted join — incident job 326 regression")
	}
}

func TestE2ESimpleArgvStaysReadable(t *testing.T) {
	r := newRig(t)

	// Shell-safe argv must join WITHOUT noise — `sleep 60`, not
	// `'sleep' '60'` (docs/README examples rely on the plain form).
	got := submitAndLaunch(t, r, "sq-simple", []string{"sleep", "60"}, 1)
	if want := "sleep 60"; got != want {
		t.Fatalf("remote command = %q, want %q", got, want)
	}
}

func TestE2EQuotedScriptWithInnerQuotes(t *testing.T) {
	r := newRig(t)

	// A script containing single quotes must survive with the '\''
	// escape sequence intact (one shell word on re-parse).
	got := submitAndLaunch(t, r, "sq-inner",
		[]string{"bash", "-lc", "echo 'hi there' && echo $HOME"}, 1)
	want := `bash -lc 'echo '\''hi there'\'' && echo $HOME'`
	if got != want {
		t.Fatalf("remote command = %q, want %q", got, want)
	}
}
