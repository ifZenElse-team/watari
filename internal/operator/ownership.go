package operator

import (
	"errors"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// ownership is how an existing object of a name the operator uses relates
// to the Egress being reconciled.
type ownership int

const (
	// ownMine: its controlling owner is this Egress (by UID).
	ownMine ownership = iota
	// ownPrevious: it belongs to a deleted Egress of the same name (its
	// controlling owner is an Egress of this name with another UID: names
	// are unique, so that object is gone and the garbage collector removes
	// this one shortly), or it is being deleted itself. Not another object's:
	// the operator waits for it to go, quietly.
	ownPrevious
	// ownOther: another live owner, or none (made by hand or another tool).
	ownOther
)

// ownedBy classifies an existing object for eg and returns its controlling
// owner as "Kind/name" ("" when none).
func ownedBy(ex *existing, eg *v1.Egress) (ownership, string) {
	own, uid := ex.owner()
	switch {
	case uid != "" && uid == eg.Metadata.UID:
		return ownMine, own
	case ex.Metadata.DeletionTimestamp != nil:
		return ownPrevious, own
	}
	for _, o := range ex.Metadata.OwnerReferences {
		if o.Controller != nil && *o.Controller && o.Kind == v1.Kind && o.Name == eg.Metadata.Name &&
			(o.APIVersion == "" || o.APIVersion == v1.APIVersion) {
			return ownPrevious, own
		}
	}
	return ownOther, own
}

// previousWaitMax is how long the operator quietly waits for the objects of
// a deleted Egress of the same name to be removed by the garbage collector
// (seconds, as a rule). Past it the wait is reported as a problem: the
// collector does not remove them (they are held by a finalizer, or the
// collector is not running).
const previousWaitMax = 2 * time.Minute

// previousRetry is when an object waiting for the previous object's
// dependents is reconciled again.
const previousRetry = 2 * time.Second

// previousError: an object the operator needs still belongs to the deleted
// previous Egress of the same name.
type previousError struct{ kind, name string }

func (e *previousError) Error() string {
	return e.kind + " " + e.name + " belongs to the previous object"
}

// checkOwner is the one ownership check of every object the operator
// creates or applies and may read (not the generated Secrets: the operator
// may only create Secrets, see secretPrevious): nil for its own object; a *previousError for an object
// of the deleted previous Egress of the same name (or one being deleted); an
// *ownedByOtherError for an object of another owner or of none.
func checkOwner(ex *existing, eg *v1.Egress, kind, name string) error {
	switch how, own := ownedBy(ex, eg); how {
	case ownMine:
		return nil
	case ownPrevious:
		return &previousError{kind: kind, name: name}
	default:
		return &ownedByOtherError{msg: notOwned(kind, name, own)}
	}
}

// ownerResult turns an error of checkOwner (or of an operation that returned
// one) into the reason and message of the reconciliation; ok false for any
// other error. A wait for the previous object is WaitingForPrevious
// (Normal) for up to previousWaitMax from its start, OwnedByOther (Warning)
// after that.
func (o *Operator) ownerResult(n names, err error) (string, i18n.Message, bool) {
	var prev *previousError
	var other *ownedByOtherError
	switch {
	case errors.As(err, &prev):
		s := o.st(n)
		now := o.now()
		o.mu.Lock()
		if s.previousSince.IsZero() {
			s.previousSince = now
		}
		if s.previousSeen.IsZero() {
			s.previousSeen = now
		}
		waited := now.Sub(s.previousSince)
		o.mu.Unlock()
		if waited < previousWaitMax {
			return ReasonWaitingForPrevious, i18n.M("op.waiting_previous", "kind", prev.kind, "name", prev.name), true
		}
		return ReasonOwnedByOther, i18n.M("op.previous_stuck", "kind", prev.kind, "name", prev.name, "age", i18n.Age(waited)), true
	case errors.As(err, &other):
		return ReasonOwnedByOther, other.msg, true
	}
	return "", i18n.Message{}, false
}

// previousGone ends a wait for the previous object's dependents.
func (o *Operator) previousGone(n names) {
	s := o.st(n)
	o.mu.Lock()
	s.previousSince = time.Time{}
	o.mu.Unlock()
}
