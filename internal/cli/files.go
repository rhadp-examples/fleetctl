package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/spf13/cobra"
)

// stdinFile is the file argument that names stdin.
const stdinFile = "-"

// readObjectFile returns the one JSON object held by the file a create command
// names, or by cmd's stdin when the name is "-". A file that cannot be read, is
// empty, or holds anything but exactly one JSON object is an unreadable-file
// error naming the file (stdin for "-").
func readObjectFile(cmd *cobra.Command, name string) (json.RawMessage, error) {
	what := "file " + name
	var (
		data []byte
		err  error
	)
	if name == stdinFile {
		what = "stdin"
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(name)
	}
	if err != nil {
		reason := err.Error()
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			reason = pathErr.Err.Error()
		}
		return nil, unreadableFile(fmt.Sprintf("cannot read %s: %s", what, reason), err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, unreadableFile(fmt.Sprintf("%s is empty", what), nil)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	var object json.RawMessage
	if err := dec.Decode(&object); err != nil {
		return nil, unreadableFile(fmt.Sprintf("%s does not hold a JSON object: %v", what, err), err)
	}
	if object[0] != '{' {
		return nil, unreadableFile(fmt.Sprintf("%s does not hold a JSON object", what), nil)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, unreadableFile(fmt.Sprintf("%s holds more than one JSON value", what), err)
	}
	return object, nil
}

// unreadableFile returns the unreadable-file error with message, found from err.
func unreadableFile(message string, err error) *ClientError {
	return newClientError(ErrorTypeUnreadableFile, message, err)
}
