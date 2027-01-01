package api

import "errors"

// Codes of errors. More may come.
const (
	InvalidRequest   = "InvalidRequest"
	InvalidPath      = "InvalidPath"
	SecretTooShort   = "SecretTooShort"
	SecretDetected   = "SecretDetected"
	SecretTooLarge   = "SecretTooLarge"
	Unauthenticated  = "Unauthenticated"
	Forbidden        = "Forbidden"
	NotFound         = "NotFound"
	HasData          = "HasData"
	MergeConflict    = "MergeConflict"
	Conflict         = "Conflict"
	StillReferenced  = "StillReferenced"
	RevisionConflict = "RevisionConflict"
	FileTooLarge     = "FileTooLarge"
	WorkspaceFull    = "WorkspaceFull"
	ValidationFailed = "ValidationFailed"
	AuditUnavailable = "AuditUnavailable"
	Unavailable      = "Unavailable"     // the outcome is unknown
	RevisionExpired  = "RevisionExpired" // what changed since is no longer known, so start again
	RateLimited      = "RateLimited"     // too many at a time

	// Of messages and tool servers.
	Denied           = "Denied" // by the team's rules
	UnknownRecipient = "UnknownRecipient"
	RecipientFailed  = "RecipientFailed"
	InboxFull        = "InboxFull"
	LoopLimit        = "LoopLimit"
	SecretNotSet     = "SecretNotSet"
	SecretNotAllowed = "SecretNotAllowed"
	SecretInvalid    = "SecretInvalid"

	// IdempotencyConflict means that the key was used for another request.
	IdempotencyConflict = "IdempotencyConflict"
)

// Values of Error.Retry.
const (
	RetryNo      = "no"
	RetrySameKey = "sameKey" // with the same Idempotency-Key, which does nothing twice
	RetryAfter   = "after"   // once the cause is gone
)

// Error is a refusal with a stable code.
type Error struct {
	Code    string    `json:"code"`
	Message string    `json:"message"`
	Retry   string    `json:"retry"` // no, sameKey or after
	Fields  []Problem `json:"fields"`
	Request string    `json:"request,omitempty"` // for finding it in the audit log
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Code returns the stable code of an error, or "" if it has none.
func Code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// Problem is what is wrong with one field of a definition.
type Problem struct {
	Object  Key    `json:"object"`
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Pos     string `json:"pos,omitempty"` // such as team.yaml:12, when it came from a file
}

func (p Problem) String() string {
	s := p.Field + ": " + p.Message
	if p.Pos != "" {
		s = p.Pos + ": " + s
	}
	return s
}
