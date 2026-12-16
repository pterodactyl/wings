package installer

import "errors"

type validationError struct {
	msg string
}

func (e *validationError) Error() string {
	return e.msg
}

func IsValidationError(err error) bool {
	var target *validationError
	return errors.As(err, &target)
}

func NewValidationError(msg string) error {
	return &validationError{msg: msg}
}
