package martin

import (
	"encoding/json"
	"testing"

	"github.com/kyle-visner/jaybase"
)

// erasingBackend returns null for erased events, as the event store does, and
// replays incrementally so that the checkpoint cache can sit on top of it.
type erasingBackend struct {
	storageBackend
	erased map[string]bool
	after  []string
}

func (b *erasingBackend) NodePayload(node jaybase.Node) ([]byte, error) {
	if b.erased[node.Hash] {
		return []byte("null"), nil
	}
	return b.storageBackend.NodePayload(node)
}

func (b *erasingBackend) EventsAfter(checkpoint string) ([]jaybase.Node, string, error) {
	b.after = append(b.after, checkpoint)
	root, err := b.CurrentRoot()
	if err != nil {
		return nil, "", err
	}
	nodes, err := b.NodesFromRoot(root)
	if err != nil {
		return nil, "", err
	}
	for i, node := range nodes {
		if node.Hash == checkpoint {
			return nodes[i+1:], root, nil
		}
	}
	return nodes, root, nil
}

func newErasingStore(t *testing.T) (*Store, *erasingBackend, Context) {
	t.Helper()
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	backend := &erasingBackend{storageBackend: store.db, erased: map[string]bool{}}
	store.db = backend
	ctx := Context{Actor: "owner"}
	if _, _, err := store.Initialize(ctx, "USD"); err != nil {
		t.Fatal(err)
	}
	return store, backend, ctx
}

// erase erases the events that match selects and records the erasure.
func (b *erasingBackend) erase(t *testing.T, match func(jaybase.Node) bool) {
	t.Helper()
	root, err := b.CurrentRoot()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := b.NodesFromRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, node := range nodes {
		if match(node) {
			b.erased[node.Hash] = true
			count++
		}
	}
	if count == 0 {
		t.Fatal("no event matched the erasure")
	}
	if _, err := b.AppendAt(jaybase.Context{Actor: "eraser", Role: "eraser"}, jaybase.AppendOptions{
		Type: typeErasureRecorded, Command: "erase", Payload: map[string]any{},
	}, root); err != nil {
		t.Fatal(err)
	}
}

func entity(id string) func(jaybase.Node) bool {
	return func(node jaybase.Node) bool { return node.EntityID == id }
}

func must[T any](t *testing.T) func(T, string, error) T {
	return func(value T, _ string, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func loadState(t *testing.T, store *Store) State {
	t.Helper()
	st, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestErasedOrganizationLeavesRelatedRecordsUsable(t *testing.T) {
	store, backend, ctx := newErasingStore(t)
	org := must[Organization](t)(store.CreateOrganization(ctx, Organization{Name: "Old Name"}))
	person := must[Person](t)(store.CreatePerson(ctx, Person{DisplayName: "Ada", Email: "ada@example.com", OrganizationID: org.ID}))
	deal, _, _, err := store.CreateDeal(ctx, Deal{Name: "Work", OrganizationID: org.ID, ExpectedClose: "2026-08-31"}, "Call", "2026-07-24")
	if err != nil {
		t.Fatal(err)
	}
	org.Name = "New Name"
	must[Organization](t)(store.UpdateOrganization(ctx, org))

	// Only the newest version is erased: the older one must not come back.
	backend.erase(t, func(node jaybase.Node) bool { return node.Type == TypeOrganizationUpdated })
	if st := loadState(t, store); len(st.Organizations) != 0 {
		t.Fatalf("an older version became current: %#v", st.Organizations)
	}
	backend.erase(t, entity(org.ID))
	st := loadState(t, store)
	if len(st.Organizations) != 0 || st.ErasedEvents != 2 {
		t.Fatalf("erased organization left a record: %#v", st.Organizations)
	}
	if st.People[person.ID].OrganizationID != "" || st.Deals[deal.ID].OrganizationID != "" {
		t.Fatal("records still point to the erased organization")
	}
	person = st.People[person.ID]
	person.Phone = "206-555-0100"
	must[Person](t)(store.UpdatePerson(ctx, person))
	if _, _, _, _, err := store.TouchDeal(ctx, deal.ID, ActivityCall, "Spoke", store.now(), "Email", "2026-07-30"); err != nil {
		t.Fatal(err)
	}
}

func TestErasedMergeSourceAndDestination(t *testing.T) {
	for _, target := range []string{"from", "into", "import"} {
		store, backend, ctx := newErasingStore(t)
		from := must[Person](t)(store.CreatePerson(ctx, Person{DisplayName: "Ada", Email: "ada@example.com"}))
		into := must[Person](t)(store.CreatePerson(ctx, Person{DisplayName: "Ada L", Phone: "206-555-0100"}))
		activity := must[Activity](t)(store.LogActivity(ctx, Activity{Kind: ActivityCall, Summary: "Spoke", PersonID: from.ID}))
		if _, err := store.MergePeople(ctx, from.ID, into.ID, "duplicate"); err != nil {
			t.Fatal(err)
		}
		switch target {
		case "from":
			backend.erase(t, entity(from.ID))
		case "into":
			backend.erase(t, entity(into.ID))
		case "import": // The source's own event is gone but its merge event is not.
			backend.erase(t, func(node jaybase.Node) bool { return node.EntityID == from.ID && node.Type == TypePersonCreated })
		}
		st := loadState(t, store)
		if _, exists := st.People[""]; exists || len(st.People) != 1 {
			t.Fatalf("%s: people = %#v", target, st.People)
		}
		want := ""
		if target == "import" {
			want = into.ID
		}
		if got := st.Activities[activity.ID].PersonID; got != want {
			t.Fatalf("%s: activity points to %q, want %q", target, got, want)
		}
	}
}

func TestErasedDealTakesItsNextTaskWithIt(t *testing.T) {
	store, backend, ctx := newErasingStore(t)
	org := must[Organization](t)(store.CreateOrganization(ctx, Organization{Name: "Acme"}))
	deal, _, _, err := store.CreateDeal(ctx, Deal{Name: "Work", OrganizationID: org.ID, ExpectedClose: "2026-08-31"}, "Call", "2026-07-24")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := store.AdvanceDeal(ctx, deal.ID, "Email", "2026-07-25"); err != nil {
		t.Fatal(err)
	}
	backend.erase(t, func(node jaybase.Node) bool { return node.Type == TypeDealAdvanced })
	if st := loadState(t, store); len(st.Deals) != 0 || len(st.Tasks) != 0 {
		t.Fatalf("a task of the erased deal is still due: %#v %#v", st.Deals, st.Tasks)
	}
}

func TestErasedMagpieAndOtherRecords(t *testing.T) {
	store, backend, ctx := newErasingStore(t)
	st := loadState(t, store)
	data, _ := json.Marshal(map[string]any{"customer": map[string]string{"id": "cust:1", "name": "Acme"}})
	if _, err := store.appendAt(ctx, "customer", "cust:1", "customer upsert", magpieEnvelope{Kind: "customer.upsert", Data: data}, st.Root); err != nil {
		t.Fatal(err)
	}
	org := must[Organization](t)(store.CreateOrganization(ctx, Organization{Name: "Acme"}))
	must[CustomerLink](t)(store.LinkCustomer(ctx, org.ID, "", "cust:1"))
	must[Task](t)(store.CreateTask(ctx, Task{Title: "Call", DueDate: "2026-07-24", OrganizationID: org.ID}))
	must[Activity](t)(store.LogActivity(ctx, Activity{Kind: ActivityNote, Summary: "Note", OrganizationID: org.ID}))

	backend.erase(t, entity("cust:1"))
	if st := loadState(t, store); len(st.MagpieCustomers) != 0 || len(st.CustomerLinks) != 0 {
		t.Fatalf("erased customer is still linked: %#v", st.CustomerLinks)
	}
	backend.erase(t, func(node jaybase.Node) bool { return node.Type == TypeTaskCreated || node.Type == TypeActivityLogged })
	if st := loadState(t, store); len(st.Tasks)+len(st.Activities) != 0 {
		t.Fatalf("blank records: %#v %#v", st.Tasks, st.Activities)
	}
}

func TestErasureDiscardsTheCheckpoint(t *testing.T) {
	store, backend, ctx := newErasingStore(t)
	cache, err := newHostedStateCache(t.TempDir(), "https://example.com", "token")
	if err != nil {
		t.Fatal(err)
	}
	store.stateCache = cache
	org := must[Organization](t)(store.CreateOrganization(ctx, Organization{Name: "Erased Co"}))
	if st := loadState(t, store); len(st.Organizations) != 1 {
		t.Fatal("organization missing")
	}
	backend.erase(t, entity(org.ID))
	backend.after = nil
	if st := loadState(t, store); len(st.Organizations) != 0 {
		t.Fatalf("the checkpoint kept erased data: %#v", st.Organizations)
	}
	if len(backend.after) != 2 || backend.after[1] != "" {
		t.Fatalf("expected a cold replay after the erasure, got %q", backend.after)
	}
	cached, found, err := cache.Load()
	if err != nil || !found || len(cached.Organizations) != 0 || cached.ErasedEvents != 1 {
		t.Fatalf("the new checkpoint is wrong: %#v %v %v", cached, found, err)
	}
	backend.after = nil
	loadState(t, store)
	if len(backend.after) != 1 || backend.after[0] == "" {
		t.Fatalf("the new checkpoint is not used: %q", backend.after)
	}
}
