package store

import "testing"

func TestSubscriptionPublishAcknowledgementKeepsNewerGeneration(t *testing.T) {
	ctx := t.Context()
	st, sub := newFingerprintStore(t)
	old, err := st.PendingSubscriptionPublishes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := old[sub.UserID]; !ok {
		t.Fatal("subscription creation was not marked pending")
	}
	if err := st.ReplaceSubEntriesMixed(ctx, sub.ID, []SubEntry{{Domain: "new.test", Kind: "block"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AcknowledgeSubscriptionPublishes(ctx, old); err != nil {
		t.Fatal(err)
	}
	pending, err := st.SubscriptionPublishPending(ctx, sub.UserID, false)
	if err != nil || !pending {
		t.Fatalf("stale acknowledgement cleared a newer write: pending=%v err=%v", pending, err)
	}
	current, err := st.PendingSubscriptionPublishes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AcknowledgeSubscriptionPublishes(ctx, current); err != nil {
		t.Fatal(err)
	}
	pending, err = st.SubscriptionPublishPending(ctx, sub.UserID, false)
	if err != nil || pending {
		t.Fatalf("current generation not acknowledged: pending=%v err=%v", pending, err)
	}
}
func TestReplayedAcknowledgementAfterSuccessfulPublish(t *testing.T) {
	ctx := t.Context()
	st, sub := newFingerprintStore(t)
	first, err := st.PendingSubscriptionPublishes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.AcknowledgeSubscriptionPublishes(ctx, first); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.SubscriptionPublishPending(ctx, sub.UserID, false); err != nil || pending {
		t.Fatalf("first acknowledgement pending=%v err=%v", pending, err)
	}
	if err = st.ReplaceSubEntriesMixed(ctx, sub.ID, []SubEntry{{Domain: "second.test", Kind: "allow"}}); err != nil {
		t.Fatal(err)
	}
	if err = st.AcknowledgeSubscriptionPublishes(ctx, first); err != nil {
		t.Fatal(err)
	}
	current, err := st.PendingSubscriptionPublishes(ctx)
	if err != nil || current[sub.UserID] == "" || current[sub.UserID] == first[sub.UserID] {
		t.Fatalf("replayed token %q lost new generation: current=%q err=%v", first[sub.UserID], current[sub.UserID], err)
	}
}
