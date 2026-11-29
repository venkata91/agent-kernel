package term

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// EditStore rewrites a harness's JSON config file (a trust store) that the
// harness may itself rewrite at any moment. edit gets the current bytes
// (empty when the file is missing) and returns the new ones; the write lands
// only if the file is unchanged since it was read, and done must confirm the
// change survived; otherwise it tries again, three times in all.
func EditStore(store string, edit func(orig []byte) ([]byte, error), done func(store string) bool) error {
	if real, err := filepath.EvalSymlinks(store); err == nil {
		store = real
	}
	if fi, err := os.Stat(store); err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", store)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s is not owned by this user", store)
		}
	}
	for i := 0; i < 3; i++ {
		ok, err := editOnce(store, edit)
		if err != nil {
			return err
		}
		if ok && done(store) {
			return nil
		}
	}
	return fmt.Errorf("%s kept changing", store)
}

func editOnce(store string, edit func([]byte) ([]byte, error)) (bool, error) {
	orig, err := os.ReadFile(store)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	before := sha256.Sum256(orig)
	out, err := edit(orig)
	if err != nil {
		return false, fmt.Errorf("%s: %w", store, err)
	}
	var rnd [8]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(filepath.Dir(store), filepath.Base(store)+".ak-trust."+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false, err
	}
	_, werr := f.Write(out)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return false, werr
	}
	now, err := os.ReadFile(store)
	if (err == nil || os.IsNotExist(err)) && sha256.Sum256(now) != before {
		os.Remove(tmp)
		return false, nil
	}
	if err := os.Rename(tmp, store); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}

// Indent formats root two-space indented, as both harnesses write their
// stores, so an edit does not reformat the whole file. It keeps orig's
// trailing newline, or adds one to a new file.
func Indent(root Object, orig []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, root.Encode(), "", "  "); err != nil {
		return nil, err
	}
	if len(orig) == 0 || bytes.HasSuffix(orig, []byte("\n")) {
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

// KV is one member of a JSON object. A store is edited as ordered members so
// keys keep their order and untouched values keep their exact bytes.
type KV struct {
	K string
	V json.RawMessage
}

type Object []KV

// DecodeObject reads a JSON object; empty or blank data is an empty one.
func DecodeObject(data []byte) (Object, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return Object{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object")
	}
	out := Object{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, KV{tok.(string), v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

func (o Object) Encode() json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	b.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		enc.Encode(m.K) // appends a newline, which Indent discards
		b.WriteByte(':')
		var c bytes.Buffer
		json.Compact(&c, m.V)
		b.Write(c.Bytes())
	}
	b.WriteByte('}')
	return b.Bytes()
}

func (o Object) Get(k string) (json.RawMessage, bool) {
	for _, m := range o {
		if m.K == k {
			return m.V, true
		}
	}
	return nil, false
}

func (o Object) Set(k string, v json.RawMessage) Object {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, KV{k, v})
}
