package store

import (
	"context"
	"testing"
	"time"

	"github.com/go-quicktest/qt"
)

// move takes the owner's envelope to another status.
func move(t *testing.T, m *Memory, id, to string) error {
	t.Helper()

	view, err := m.GetEnvelope(context.Background(), id, "user-a", "")
	qt.Assert(t, qt.IsNil(err))
	_, err = m.ApplyTransition(context.Background(), id, "user-a", to, view.Envelope.Version)

	return err
}

func statusOf(t *testing.T, m *Memory, id string) string {
	t.Helper()

	state, err := m.EnvelopeState(context.Background(), id)
	qt.Assert(t, qt.IsNil(err))

	return state.Status
}

// sentWithSlots is a sent envelope with the given number of signer slots.
func sentWithSlots(t *testing.T, m *Memory, slots int) (string, []string) {
	t.Helper()

	id, ids := draftWithDocAndSlots(t, m, "user-a", false, slots)
	qt.Assert(t, qt.IsNil(move(t, m, id, "sent")))

	return id, ids
}

func claimed(t *testing.T, m *Memory, id, slot, job string) *Finishing {
	t.Helper()

	res, err := m.ClaimSlotFinishing(context.Background(), id, slot, job, 300)
	qt.Assert(t, qt.IsNil(err))

	return res
}

func TestAFinishingIsGrantedOnlyWhileTheEnvelopeIsOpen(t *testing.T) {
	for status, reason := range map[string]string{
		"draft":       ReasonNotOpen,
		"sent":        "",
		"in_progress": "",
		"completed":   ReasonNotOpen,
		"declined":    ReasonDeclined,
		"expired":     ReasonExpired,
		"cancelled":   ReasonCancelled,
	} {
		t.Run(status, func(t *testing.T) {
			m := NewMemory()
			id, slots := draftWithDocAndSlots(t, m, "user-a", false, 1)
			if status != "draft" {
				qt.Assert(t, qt.IsNil(move(t, m, id, status)))
			}

			res := claimed(t, m, id, slots[0], "job-1")
			qt.Check(t, qt.Equals(res.Granted, reason == ""))
			qt.Check(t, qt.Equals(res.Reason, reason))
			qt.Check(t, qt.Equals(res.Until.IsZero(), reason != ""))
		})
	}
}

func TestASignedOrDeclinedSlotIsNotFinished(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, slots := sentWithSlots(t, m, 2)
	_, err := m.MarkSlotSigned(ctx, id, slots[0], "sig-1", "ref-1", "job-1")
	qt.Assert(t, qt.IsNil(err))

	qt.Check(t, qt.Equals(claimed(t, m, id, slots[0], "job-2").Reason, ReasonSlotSigned))

	_, err = m.ClaimSlotFinishing(ctx, id, "no-such-slot", "job-2", 300)
	qt.Check(t, qt.ErrorIs(err, ErrNotFound))
	_, err = m.ClaimSlotFinishing(ctx, "no-such-envelope", slots[0], "job-2", 300)
	qt.Check(t, qt.ErrorIs(err, ErrNotFound))
}

func TestAnExpiryThatHasPassedRefusesAFinishingBeforeTheSweep(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	expiry := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	created, err := m.CreateEnvelope(ctx, CreateEnvelopeInput{Owner: "user-a", Expiry: expiry.Format(time.RFC3339)})
	qt.Assert(t, qt.IsNil(err))
	slot, err := m.AddSlot(ctx, AddSlotInput{EnvelopeID: created.ID, Owner: "user-a"})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(move(t, m, created.ID, "sent")))

	m.now = func() time.Time { return expiry.Add(-time.Second) }
	qt.Check(t, qt.IsTrue(claimed(t, m, created.ID, slot, "job-1").Granted))

	m.now = func() time.Time { return expiry.Add(time.Second) }
	qt.Check(t, qt.Equals(claimed(t, m, created.ID, slot, "job-1").Reason, ReasonExpired))
}

func TestOneJobHoldsASlotsFinishing(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	id, slots := sentWithSlots(t, m, 1)

	qt.Assert(t, qt.IsTrue(claimed(t, m, id, slots[0], "job-1").Granted))
	qt.Check(t, qt.Equals(claimed(t, m, id, slots[0], "job-2").Reason, ReasonBusy))
	qt.Check(t, qt.IsTrue(claimed(t, m, id, slots[0], "job-1").Granted))

	// Another job's release changes nothing.
	qt.Assert(t, qt.IsNil(m.ReleaseSlotFinishing(ctx, id, slots[0], "job-2")))
	qt.Check(t, qt.ErrorIs(move(t, m, id, "cancelled"), ErrFinishing))

	qt.Assert(t, qt.IsNil(m.ReleaseSlotFinishing(ctx, id, slots[0], "job-1")))
	qt.Check(t, qt.IsNil(move(t, m, id, "cancelled")))
}

func TestAFinishingClaimEndsByItself(t *testing.T) {
	for _, tc := range []struct {
		ttl  int
		life time.Duration
	}{
		{0, 300 * time.Second},
		{30, 30 * time.Second},
		{601, 600 * time.Second},
		{-5, time.Second},
	} {
		m := NewMemory()
		id, slots := sentWithSlots(t, m, 1)
		start := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
		m.now = func() time.Time { return start }

		res, err := m.ClaimSlotFinishing(context.Background(), id, slots[0], "job-1", tc.ttl)
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(res.Until, start.Add(tc.life)))

		m.now = func() time.Time { return start.Add(tc.life - time.Second) }
		qt.Check(t, qt.ErrorIs(move(t, m, id, "cancelled"), ErrFinishing))
		qt.Check(t, qt.Equals(statusOf(t, m, id), "sent"))

		m.now = func() time.Time { return start.Add(tc.life + time.Second) }
		qt.Check(t, qt.IsNil(move(t, m, id, "cancelled")))
	}
}

func TestAnEnvelopeIsNotClosedWhileASignatureIsBeingAdded(t *testing.T) {
	ctx := context.Background()

	for _, to := range []string{"cancelled", "declined", "expired", "draft"} {
		m := NewMemory()
		id, slots := sentWithSlots(t, m, 1)
		qt.Assert(t, qt.IsTrue(claimed(t, m, id, slots[0], "job-1").Granted))

		qt.Check(t, qt.ErrorIs(move(t, m, id, to), ErrFinishing), qt.Commentf("to %s", to))
		qt.Check(t, qt.Equals(statusOf(t, m, id), "sent"))
	}

	// A decline of the same or of another slot.
	m := NewMemory()
	id, slots := sentWithSlots(t, m, 2)
	qt.Assert(t, qt.IsTrue(claimed(t, m, id, slots[0], "job-1").Granted))
	for _, slot := range slots {
		_, err := m.DeclineSlot(ctx, id, slot, "user-a", "")
		qt.Check(t, qt.ErrorIs(err, ErrFinishing))
	}
	// One with no right to the slot learns nothing of the claim.
	_, err := m.DeclineSlot(ctx, id, slots[1], "stranger", "")
	qt.Check(t, qt.ErrorIs(err, ErrNotFound))
	view, err := m.GetEnvelope(ctx, id, "user-a", "")
	qt.Assert(t, qt.IsNil(err))
	for _, s := range view.Slots {
		qt.Check(t, qt.Not(qt.Equals(s.Status, "declined")))
	}

	// The signature that was being added is recorded, which ends its claim.
	_, err = m.MarkSlotSigned(ctx, id, slots[0], "sig-1", "ref-1", "job-1")
	qt.Assert(t, qt.IsNil(err))
	qt.Check(t, qt.IsNil(move(t, m, id, "cancelled")))
}

func TestTheSweepLeavesAnEnvelopeWhoseSignatureIsBeingAdded(t *testing.T) {
	ctx := context.Background()
	m := NewMemory()
	expiry := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	created, err := m.CreateEnvelope(ctx, CreateEnvelopeInput{Owner: "user-a", Expiry: expiry.Format(time.RFC3339)})
	qt.Assert(t, qt.IsNil(err))
	slot, err := m.AddSlot(ctx, AddSlotInput{EnvelopeID: created.ID, Owner: "user-a"})
	qt.Assert(t, qt.IsNil(err))
	qt.Assert(t, qt.IsNil(move(t, m, created.ID, "sent")))
	m.now = func() time.Time { return expiry.Add(-time.Second) }
	qt.Assert(t, qt.IsTrue(claimed(t, m, created.ID, slot, "job-1").Granted))

	sweep := func(at time.Time) []string {
		m.now = func() time.Time { return at }
		res, err := m.SweepRetention(ctx, RetentionWindow{ExpireBefore: at})
		qt.Assert(t, qt.IsNil(err))

		return res.Expired
	}
	qt.Check(t, qt.HasLen(sweep(expiry.Add(time.Minute)), 0))
	qt.Check(t, qt.Equals(statusOf(t, m, created.ID), "sent"))
	qt.Check(t, qt.DeepEquals(sweep(expiry.Add(10*time.Minute)), []string{created.ID}))
}

// A signature reported on a closed envelope stays on its slot, as a fact, and the
// envelope stays closed.
func TestASignatureDoesNotCompleteAClosedEnvelope(t *testing.T) {
	ctx := context.Background()

	for _, status := range []string{"cancelled", "declined", "expired", "draft"} {
		m := NewMemory()
		id, slots := sentWithSlots(t, m, 1)
		qt.Assert(t, qt.IsNil(move(t, m, id, status)))

		res, err := m.MarkSlotSigned(ctx, id, slots[0], "sig-1", "ref-1", "job-1")
		qt.Assert(t, qt.IsNil(err))
		qt.Check(t, qt.Equals(res.Status, "signed"))
		qt.Check(t, qt.Equals(res.EnvelopeStatus, status))
		qt.Check(t, qt.Equals(statusOf(t, m, id), status))
	}
}
