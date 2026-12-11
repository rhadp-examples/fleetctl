package cli

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
)

// The error_type values of the failures fleetctl finds on its own side, before
// or instead of an answer of the fleet service.
const (
	// ErrorTypeUsage is a mistake on the command line or in the settings: an
	// unknown command or flag, a flag value of the wrong kind, a wrong number
	// of arguments, a missing credential or endpoint.
	ErrorTypeUsage = "usage"
	// ErrorTypeUnreachable is a request that got no answer from the fleet
	// service: the connection failed or the answer did not arrive in time.
	ErrorTypeUnreachable = "unreachable"
	// ErrorTypeUntrustedCertificate is a fleet service whose certificate is
	// signed neither by the CA file's authorities nor by one the system
	// trusts; neither the request nor the credential was sent.
	ErrorTypeUntrustedCertificate = "untrusted-certificate"
	// ErrorTypeUnreadableFile is the file of a create command that cannot be
	// read, is empty, or does not hold exactly one JSON object; nothing was
	// sent.
	ErrorTypeUnreadableFile = "unreadable-file"
	// ErrorTypeConfirmRequired is a delete given without --confirm; nothing
	// was sent and nothing deleted.
	ErrorTypeConfirmRequired = "confirm-required"
)

// clientErrorCode is the code of a ClientError, and fleetctl's exit code for one.
const clientErrorCode = 2

// APIError is an error answer of the fleet service: its HTTP status, message
// and error_type as the service sent them. apikit's error printer prints all
// three, and apikit's exit code for it is 1.
type APIError struct {
	Code      int
	Message   string
	ErrorType string
}

func (e *APIError) Error() string { return e.Message }

// ErrorCode returns the HTTP status of the answer.
func (e *APIError) ErrorCode() int { return e.Code }

// ErrorMessage returns the message of the answer.
func (e *APIError) ErrorMessage() string { return e.Message }

// ErrorErrorType returns the error_type of the answer.
func (e *APIError) ErrorErrorType() string { return e.ErrorType }

// ClientError is a failure fleetctl found on its own side: a usage mistake, a
// fleet service it could not reach, or one whose certificate it does not
// trust. Its code is 2. apikit's error printer prints its code, message and
// error_type; apikit's exit code for it would be 1, so fleetctl's main maps it
// to 2 itself.
type ClientError struct {
	ErrorType string
	Message   string
	err       error
}

func newClientError(errorType, message string, err error) *ClientError {
	return &ClientError{ErrorType: errorType, Message: message, err: err}
}

func (e *ClientError) Error() string { return e.Message }

// Unwrap returns the error the failure was found from, if any.
func (e *ClientError) Unwrap() error { return e.err }

// ErrorCode returns 2, the code of every client-side failure.
func (e *ClientError) ErrorCode() int { return clientErrorCode }

// ErrorMessage returns the message of the failure.
func (e *ClientError) ErrorMessage() string { return e.Message }

// ErrorErrorType returns the error_type of the failure.
func (e *ClientError) ErrorErrorType() string { return e.ErrorType }

// IsClientError reports whether err is, or wraps, a ClientError.
func IsClientError(err error) bool {
	var ce *ClientError
	return errors.As(err, &ce)
}

// runReachedKey marks the context of a command that passed every check before
// its run: its flags, its arguments, the credential and the required flags.
type runReachedKey struct{}

// markRunReached returns ctx marked as the context of a command that reached
// its run.
func markRunReached(ctx context.Context) context.Context {
	return context.WithValue(ctx, runReachedKey{}, true)
}

// runReached reports whether cmd passed every check before its run.
func runReached(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Context() == nil {
		return false
	}
	reached, _ := cmd.Context().Value(runReachedKey{}).(bool)
	return reached
}

// UsageError returns err, the error executing the root command returned with
// cmd, as a usage error when cmd failed before its run: the command was
// unknown, a flag was unknown or its value of the wrong kind, the arguments
// were wrong, the endpoint or the credential was missing, or a required flag
// was not given. An error of a command's run, and an error that already
// carries an error_type, are returned unchanged.
func UsageError(cmd *cobra.Command, err error) error {
	if err == nil || runReached(cmd) || IsClientError(err) {
		return err
	}
	var typed interface{ ErrorErrorType() string }
	if errors.As(err, &typed) && typed.ErrorErrorType() != "" {
		return err
	}
	return newClientError(ErrorTypeUsage, err.Error(), err)
}
