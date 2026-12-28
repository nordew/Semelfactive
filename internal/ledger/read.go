package ledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Caps on the files of a run directory and on a matrix. A run has some tens of
// events, requests and effects of well under 1 KiB each, so only a damaged or
// hostile file comes near them. A matrix line is one run, about 200 bytes.
const (
	MaxFileBytes = 16 << 20
	MaxLineBytes = 64 << 10 // newline included
)

// Errors a file that will not be read is reported with.
var (
	ErrNotRegular   = errors.New("not a regular file")
	ErrFileTooLarge = errors.New("file too large")
	ErrLineTooLong  = errors.New("line too long")
	ErrKey          = errors.New("repeated or misspelled key")
)

// OpenRegular opens path for reading and refuses a symlink and anything but a
// regular file. The repository is public and git stores symlinks, so a result
// file could point at /dev/zero.
func OpenRegular(path string) (*os.File, error) {
	// O_NONBLOCK so that opening a FIFO does not wait for a writer
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s: %w: %w", path, ErrNotRegular, err)
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s: %w", path, ErrNotRegular)
	}
	if err != nil {
		_ = f.Close() // nothing was read
		return nil, err
	}
	return f, nil
}

// ReadCapped reads all of r. It takes no more than one byte over maxBytes and
// refuses a line longer than maxLine.
func ReadCapped(r io.Reader, maxBytes, maxLine int) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBytes {
		return nil, fmt.Errorf("%w: over %d bytes", ErrFileTooLarge, maxBytes)
	}
	n := 0
	for line := range bytes.Lines(body) {
		n++
		if len(line) > maxLine {
			return nil, fmt.Errorf("line %d: %w: over %d bytes", n, ErrLineTooLong, maxLine)
		}
	}
	return body, nil
}

// DecodeStrict decodes the one JSON value of data into the struct v points at.
// Unlike encoding/json it refuses a repeated key and a key that is not spelled
// as its field is, either of which lets a file say one thing to a reviewer and
// another to the program.
func DecodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("more than one value")
	}
	return checkKeys(json.NewDecoder(bytes.NewReader(data)), reflect.TypeOf(v))
}

// checkKeys walks the next value of dec, which has already decoded into a t
func checkKeys(dec *json.Decoder, t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	token, err := dec.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('['):
		for dec.More() {
			if err := checkKeys(dec, t.Elem()); err != nil {
				return err
			}
		}
	case json.Delim('{'):
		// the types read here are flat structs with every field tagged
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			fields[name] = t.Field(i).Type
		}
		for dec.More() {
			token, err := dec.Token()
			if err != nil {
				return err
			}
			key, _ := token.(string) // an object key is always a string
			field, ok := fields[key]
			if !ok {
				return fmt.Errorf("%w %q", ErrKey, key)
			}
			delete(fields, key)
			if err := checkKeys(dec, field); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

// HasControl reports whether any value has a control character, with which a
// value that is printed could forge lines of output.
func HasControl(values ...string) bool {
	return slices.ContainsFunc(values, func(v string) bool { return strings.ContainsFunc(v, unicode.IsControl) })
}

// The three checks below keep a run directory within what Postgres stores as
// written, so that the SQL oracle sees the values the Go oracles see.

// Microsecond cuts t to what timestamptz keeps. The column would round a finer
// time, possibly past the instant it is compared with.
func Microsecond(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func finer(times ...time.Time) bool {
	return slices.ContainsFunc(times, func(t time.Time) bool { return !t.Equal(Microsecond(t)) })
}

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// IsUUID reports whether s is a uuid as the column prints it. Other spellings of
// one uuid are one row there and two strings here.
func IsUUID(s string) bool { return canonicalUUID.MatchString(s) }

// HasNUL reports whether any of values holds a NUL, which a text column refuses.
func HasNUL(values ...string) bool {
	return slices.ContainsFunc(values, func(v string) bool { return strings.ContainsRune(v, 0) })
}
