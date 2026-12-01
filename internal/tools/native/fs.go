package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"nanoagent/internal/tools"
)

const (
	defaultRead = 1200 // bytes, roughly 300 to 400 tokens
	maxRead     = 3000
	maxEntries  = 100
	chunk       = 512
)

// Workspace confines every path to one directory. os.Root resolves each
// component relative to an open descriptor, so symlinks cannot escape it even
// if the tree changes during the call.
type Workspace struct{ root *os.Root }

func OpenWorkspace(dir string) (*Workspace, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("workspace: %w", err)
	}
	return &Workspace{r}, nil
}

func (w *Workspace) Close() error { return w.root.Close() }

// clean accepts only relative slash paths that stay inside the workspace.
func clean(p string) (string, error) {
	if p == "" || strings.ContainsAny(p, "\\\x00") || path.IsAbs(p) {
		return "", tools.Failure("access denied: use a path relative to the workspace")
	}
	c := path.Clean(p)
	if !fs.ValidPath(c) { // also rejects ".."
		return "", tools.Failure("access denied: use a path relative to the workspace")
	}
	return c, nil
}

// open never blocks on special files: the descriptor is opened non-blocking and
// its type is checked on the descriptor itself, so there is no race.
func (w *Workspace) open(p string, dir bool) (*os.File, os.FileInfo, error) {
	c, err := clean(p)
	if err != nil {
		return nil, nil, err
	}
	f, err := w.root.OpenFile(c, os.O_RDONLY|openFlags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, tools.Failure("not found")
		}
		return nil, nil, tools.Failure("access denied")
	}
	info, err := f.Stat()
	switch {
	case err != nil:
		err = tools.Failure("access denied")
	case dir && !info.IsDir():
		err = tools.Failure("not a directory")
	case !dir && !info.Mode().IsRegular():
		err = tools.Failure("not a regular file")
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

type ReadFile struct{ WS *Workspace }

func (ReadFile) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name:        "read_file",
		Description: "Read part of a text file in the workspace.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path"],"properties":{` +
			`"path":{"type":"string","minLength":1,"maxLength":512,"description":"Relative path"},` +
			`"offset":{"type":"integer","minimum":0,"description":"Start byte"},` +
			`"length":{"type":"integer","minimum":1,"maximum":3000}}}`),
		ReadOnly: true,
		Tags:     []string{"files"},
	}
}

func (t ReadFile) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	in := struct {
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Length int    `json:"length"`
	}{Length: defaultRead}
	if err := json.Unmarshal(args, &in); err != nil || in.Offset < 0 || in.Length < 1 || in.Length > maxRead {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	f, info, err := t.WS.open(in.Path, false)
	if err != nil {
		return tools.ToolResult{}, err
	}
	defer f.Close()

	buf := make([]byte, 0, in.Length)
	end := false
	for len(buf) < in.Length && !end {
		if err := ctx.Err(); err != nil {
			return tools.ToolResult{}, err
		}
		n := min(chunk, in.Length-len(buf))
		k, err := f.ReadAt(buf[len(buf):len(buf)+n], in.Offset+int64(len(buf)))
		buf = buf[:len(buf)+k]
		if errors.Is(err, io.EOF) {
			end = true
		} else if err != nil {
			return tools.ToolResult{}, tools.Failure("read failed")
		}
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return tools.ToolResult{}, tools.Failure("not a text file")
	}
	// Drop a rune cut by the end of the window, so that the next offset resumes
	// on a boundary. Anything else invalid is replaced.
	if !end {
		for i := 1; i < utf8.UTFMax && i <= len(buf); i++ {
			if b := buf[len(buf)-i]; utf8.RuneStart(b) {
				if b >= utf8.RuneSelf && !utf8.FullRune(buf[len(buf)-i:]) && i < len(buf) {
					buf = buf[:len(buf)-i]
				}
				break
			}
		}
	}
	next := in.Offset + int64(len(buf))
	more := next < info.Size() && len(buf) > 0
	var out strings.Builder
	fmt.Fprintf(&out, "[%s: bytes %d-%d of %d]\n", printable(path.Base(in.Path)), in.Offset, next, info.Size())
	out.WriteString(strings.ToValidUTF8(string(buf), "�"))
	if more {
		fmt.Fprintf(&out, "\n[more: offset=%d]", next)
	}
	return tools.ToolResult{Text: out.String(), Truncated: more}, nil
}

type ListDir struct{ WS *Workspace }

func (ListDir) Spec() tools.ToolSpec {
	return tools.ToolSpec{
		Name:        "list_dir",
		Description: "List a workspace directory.",
		Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["path"],"properties":{` +
			`"path":{"type":"string","minLength":1,"maxLength":512,"description":"Relative path, . for root"}}}`),
		ReadOnly: true,
		Tags:     []string{"files"},
	}
}

func (t ListDir) Execute(ctx context.Context, args json.RawMessage) (tools.ToolResult, error) {
	var in struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return tools.ToolResult{}, tools.ErrInvalidArgs
	}
	f, _, err := t.WS.open(in.Path, true)
	if err != nil {
		return tools.ToolResult{}, err
	}
	defer f.Close()
	var names []string
	for len(names) <= maxEntries {
		if err := ctx.Err(); err != nil {
			return tools.ToolResult{}, err
		}
		es, err := f.ReadDir(min(25, maxEntries+1-len(names)))
		for _, e := range es {
			n := printable(e.Name())
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return tools.ToolResult{}, tools.Failure("read failed")
		}
	}
	truncated := len(names) > maxEntries
	if truncated {
		names = names[:maxEntries]
	}
	slices.Sort(names)
	head := fmt.Sprintf("[%d entries]", len(names))
	if truncated {
		head = fmt.Sprintf("[first %d entries found; there are more]", maxEntries)
	}
	return tools.ToolResult{Text: head + "\n" + strings.Join(names, "\n"), Truncated: truncated}, nil
}

// printable stops file names from injecting line breaks or control codes.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(s, "?"))
}
