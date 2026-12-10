package errutil

// AppendError appends err.Error() to lines only when err is non-nil so nil
// errors do not introduce blank description entries in structured errors.
func AppendError(lines []string, err error) []string {
	if err == nil {
		return lines
	}
	return append(lines, err.Error())
}
