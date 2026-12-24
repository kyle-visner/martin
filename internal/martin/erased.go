package martin

import (
	"bytes"
	"strings"

	"github.com/kyle-visner/jaybase"
)

// typeErasureRecorded is the event store's record that earlier events were
// permanently erased or that an erased entity may be written again.
const typeErasureRecorded = "stellarjay.erase"

// isErasedPayload reports whether the event store returned null in place of an
// erased payload. Martin and Magpie always write an object, never null.
func isErasedPayload(payload []byte) bool {
	return bytes.Equal(bytes.TrimSpace(payload), []byte("null"))
}

func recordsErasure(nodes []jaybase.Node) bool {
	for _, node := range nodes {
		if node.Type == typeErasureRecorded {
			return true
		}
	}
	return false
}

// applyErased replays an event whose contents are gone. The record leaves the
// workspace, so that an older value never becomes current again. A later event
// holds the whole record and brings it back.
func applyErased(st *State, node jaybase.Node) {
	st.ErasedEvents++
	id, eventType := node.EntityID, node.Type
	if record, ok := magpieRecordType(eventType); ok {
		eventType = record
	}
	switch eventType {
	case TypeOrganizationCreated, TypeOrganizationUpdated, TypeOrganizationArchived, TypeOrganizationMerged:
		delete(st.Organizations, id)
	case TypePersonCreated, TypePersonUpdated, TypePersonArchived, TypePersonMerged:
		delete(st.People, id)
	case TypeDealCreated, TypeDealAdvanced, TypeDealTouched, TypeDealWon, TypeDealLost, TypeDealReopened:
		delete(st.Tasks, st.Deals[id].NextTaskID)
		delete(st.Deals, id)
	case TypeActivityLogged:
		delete(st.Activities, id)
	case TypeTaskCreated, TypeTaskCompleted, TypeTaskCanceled:
		delete(st.Tasks, id)
	case TypeCustomerLinkCreated, TypeCustomerLinkRemoved:
		delete(st.CustomerLinks, id)
	case "rbac.role":
		delete(st.MagpieRoles, strings.TrimPrefix(id, "role:"))
	case "rbac.user":
		delete(st.MagpieUsers, strings.TrimPrefix(id, "user:"))
	case "customer":
		delete(st.MagpieCustomers, id)
	case "invoice":
		delete(st.MagpieInvoices, id)
	}
}

// dropErasedReferences clears references to records that were erased, so the
// records that pointed to them can still be read and changed. Martin checks
// every reference before a write, so only an erasure leaves one dangling.
func dropErasedReferences(st *State) {
	if st.ErasedEvents == 0 {
		return
	}
	clearMissing := func(organizationID, personID, dealID *string) bool {
		changed := false
		if _, ok := st.Organizations[*organizationID]; !ok && *organizationID != "" {
			*organizationID, changed = "", true
		}
		if _, ok := st.People[*personID]; !ok && *personID != "" {
			*personID, changed = "", true
		}
		if _, ok := st.Deals[*dealID]; !ok && *dealID != "" {
			*dealID, changed = "", true
		}
		return changed
	}
	var none string
	for id, person := range st.People {
		if clearMissing(&person.OrganizationID, &none, &none) {
			st.People[id] = person
		}
	}
	for id, deal := range st.Deals {
		if clearMissing(&deal.OrganizationID, &deal.PersonID, &none) {
			st.Deals[id] = deal
		}
	}
	for id, activity := range st.Activities {
		if clearMissing(&activity.OrganizationID, &activity.PersonID, &activity.DealID) {
			st.Activities[id] = activity
		}
	}
	for id, task := range st.Tasks {
		if clearMissing(&task.OrganizationID, &task.PersonID, &task.DealID) {
			st.Tasks[id] = task
		}
	}
	for id, link := range st.CustomerLinks {
		_, customerOK := st.MagpieCustomers[link.MagpieCustomerID]
		clearMissing(&link.OrganizationID, &link.PersonID, &none)
		if !customerOK || (link.OrganizationID == "" && link.PersonID == "") {
			delete(st.CustomerLinks, id)
		}
	}
}
