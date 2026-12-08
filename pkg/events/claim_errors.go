package events

import "errors"

// ErrEventClaimLost reports that a delivery outcome lost the claim it was
// recorded against: the stored row no longer carries the caller's claim ID,
// because a stop request canceled the event, the row is gone, or another
// dispatch pass reclaimed it.
//
// Callers that have already prepared work for the event (for example a
// scheduler run) must not execute it after seeing this error: the event is
// canceled or owned by another worker, so running would start work the stop
// request promised not to start.
var ErrEventClaimLost = errors.New("event delivery claim lost")
