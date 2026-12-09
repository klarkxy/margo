package store

import (
	"errors"
	"fmt"
)

var ErrPublishPending = errors.New("draft publication needs reconciliation")

type PublishPendingError struct {
	DraftID string
	Cause   error
}

func (e *PublishPendingError) Command() string { return "margo post " + e.DraftID + " --reconcile" }

func (e *PublishPendingError) Error() string {
	message := fmt.Sprintf("%s: %s; run %s to check the original review without reposting", ErrPublishPending, e.DraftID, e.Command())
	if e.Cause != nil {
		message += ": " + e.Cause.Error()
	}
	return message
}

func (e *PublishPendingError) Is(target error) bool { return target == ErrPublishPending }
func (e *PublishPendingError) Unwrap() error        { return e.Cause }
