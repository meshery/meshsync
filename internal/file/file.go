package file

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

func GenerateUniqueFileNameForSnapshot(format string) (string, error) {
	trimmed := strings.TrimLeft(strings.TrimSpace(format), ".")
	if trimmed == "" || strings.ContainsAny(trimmed, "/\\ \t\r\n") {
		return "", ErrInvalidSnapshotFormat(format)
	}
	format = trimmed

	// Get the current date and time
	currentTime := time.Now()

	// Format the current date in YYYYMMDD format
	currentDate := currentTime.Format("20060102")

	slug := fmt.Sprintf("meshery-cluster-snapshot-%s", currentDate)

	name := ""
	gotTheName := false
	for i := 0; i < 1024; i++ {
		name = fmt.Sprintf("%s-%02d.%s", slug, i, format)
		// Use os.Stat to check if the file exists
		_, err := os.Stat(name)
		if os.IsNotExist(err) {
			gotTheName = true
			break
		}
		if err != nil {
			return "", err
		}
	}

	if !gotTheName {
		return "", errors.New("no unique name available")
	}
	return name, nil
}

// RequireEmpty returns an error if filename exists and has content.
func RequireEmpty(filename string) error {
	info, err := os.Stat(filename)
	if err == nil && info.Size() > 0 {
		return ErrOutputFileNotEmpty(filename)
	}
	return nil
}
