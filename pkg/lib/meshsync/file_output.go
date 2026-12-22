package meshsync

import (
	"errors"
	"path"
	"strings"

	"github.com/meshery/meshsync/internal/file"
	"github.com/meshery/meshsync/internal/output"
)

// fileOutput holds the files of file output mode. Its methods accept a nil
// receiver, which stands for broker mode.
type fileOutput struct {
	writer output.Writer
	files  []*file.YAMLWriter
	closed bool
}

// outputFileNames returns the files to write, the main file last.
func outputFileNames(options Options) ([]string, error) {
	filename := options.OutputFileName
	defaultFormat := "yaml"
	if filename == "" {
		var err error
		if filename, err = file.GenerateUniqueFileNameForSnapshot(defaultFormat); err != nil {
			return nil, err
		}
	}
	names := []string{filename}
	if options.OutputExtendedFile {
		ext := path.Ext(filename)
		if ext == "" {
			ext = "." + defaultFormat
		}
		names = []string{strings.TrimSuffix(filename, ext) + "-extended" + ext, filename}
	}

	// Files are opened for appending. A one-shot snapshot must not be mixed
	// with objects of an earlier one.
	if options.exitAfterSync {
		for _, name := range names {
			if err := file.RequireEmpty(name); err != nil {
				return nil, err
			}
		}
	}
	return names, nil
}

func openFileOutput(options Options) (*fileOutput, error) {
	names, err := outputFileNames(options)
	if err != nil {
		return nil, err
	}
	files := &fileOutput{}
	for _, name := range names {
		fw, err := file.NewYAMLWriter(name)
		if err != nil {
			_ = files.close()
			return nil, err
		}
		files.files = append(files.files, fw)
	}

	main := len(files.files) - 1
	var writers []output.Writer
	// The extended file holds every message, so it can have more than one
	// manifest for the same resource.
	for _, extended := range files.files[:main] {
		writers = append(writers, output.NewFileWriter(extended))
	}
	// The main file holds each resource once, without duplicates.
	writers = append(writers, output.NewInMemoryDeduplicatorStreamingWriter(output.NewFileWriter(files.files[main])))
	files.writer = output.NewCompositeWriter(writers...)
	return files, nil
}

// interrupt fails the writes in progress and all later ones.
func (f *fileOutput) interrupt() {
	if f == nil {
		return
	}
	for _, fw := range f.files {
		fw.Interrupt()
	}
}

// close closes the files once. It waits for a write in progress.
func (f *fileOutput) close() error {
	if f == nil || f.closed {
		return nil
	}
	f.closed = true
	var errs []error
	for _, fw := range f.files {
		errs = append(errs, fw.Close())
	}
	return errors.Join(errs...)
}

// abandon leaves the files to the blocked write that still holds them, so close
// does not wait for it.
func (f *fileOutput) abandon() {
	if f != nil {
		f.closed = true
	}
}
