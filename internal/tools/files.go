package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const maxRead = 100 << 10

// ReadFile returns a text file's contents.
type ReadFile struct{}

func (ReadFile) Name() string { return "read_file" }
func (ReadFile) Description() string {
	return "Read a text file. Paths are absolute or start with ~/. Returns at most 100 KB."
}
func (ReadFile) Schema() map[string]any {
	return schema(map[string]any{"path": str("file to read")})
}
func (ReadFile) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ Path string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	p, err := env.absPath(in.Path)
	if err != nil {
		return nil, err
	}
	if err := env.Policy.CheckRead(p); err != nil {
		return nil, err
	}
	return &Call{Summary: "read " + p, Run: func(context.Context) (Output, error) {
		f, err := os.Open(p)
		if err != nil {
			return Output{}, err
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxRead+1))
		if err != nil {
			return Output{}, err
		}
		text := string(b)
		if len(b) > maxRead {
			text = string(b[:maxRead]) + "\n[file continues; only the first 100 KB shown]"
		}
		return Output{Text: text, Untrusted: !env.trusted(p), Source: p}, nil
	}}, nil
}

// ListDir lists a folder.
type ListDir struct{}

func (ListDir) Name() string { return "list_dir" }
func (ListDir) Description() string {
	return "List the entries of a folder, with sizes. Folders end in /."
}
func (ListDir) Schema() map[string]any {
	return schema(map[string]any{"path": str("folder to list")})
}
func (ListDir) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ Path string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	p, err := env.absPath(in.Path)
	if err != nil {
		return nil, err
	}
	if err := env.Policy.CheckRead(p); err != nil {
		return nil, err
	}
	return &Call{Summary: "list " + p, Run: func(context.Context) (Output, error) {
		entries, err := os.ReadDir(p)
		if err != nil {
			return Output{}, err
		}
		var b strings.Builder
		for i, e := range entries {
			if i == 500 {
				fmt.Fprintf(&b, "[%d more entries]\n", len(entries)-500)
				break
			}
			if e.IsDir() {
				fmt.Fprintf(&b, "%s/\n", e.Name())
				continue
			}
			size := int64(-1)
			if info, err := e.Info(); err == nil {
				size = info.Size()
			}
			fmt.Fprintf(&b, "%s\t%d bytes\n", e.Name(), size)
		}
		// File names can carry text too, so names from outside the
		// workspace count as untrusted.
		return Output{Text: b.String(), Untrusted: !env.trusted(p), Source: p}, nil
	}}, nil
}

// WriteFile creates or replaces a file, or appends to it.
type WriteFile struct{}

func (WriteFile) Name() string { return "write_file" }
func (WriteFile) Description() string {
	return "Create or overwrite a text file, or append to it. Missing parent folders are created. Can be undone."
}
func (WriteFile) Schema() map[string]any {
	return schema(map[string]any{
		"path":    str("file to write"),
		"content": str("text to write"),
		"append":  map[string]any{"type": "boolean", "description": "add to the end instead of replacing"},
	}, "append")
}
func (WriteFile) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct {
		Path, Content string
		Append        bool
	}
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	p, err := env.absPath(in.Path)
	if err != nil {
		return nil, err
	}
	if err := env.Policy.CheckWrite(p); err != nil {
		return nil, err
	}
	verb := "write"
	if in.Append {
		verb = "append to"
	}
	// Snapshot the highest missing parent, so undo also removes folders
	// this call created.
	return &Call{Summary: verb + " " + p, Paths: []string{highestMissing(p)}, Mutates: true, Run: func(context.Context) (Output, error) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return Output{}, err
		}
		flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if in.Append {
			flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
		}
		f, err := os.OpenFile(p, flag, 0o644)
		if err != nil {
			return Output{}, err
		}
		if _, err := f.WriteString(in.Content); err != nil {
			f.Close()
			return Output{}, err
		}
		return Output{Text: fmt.Sprintf("wrote %d bytes to %s", len(in.Content), p)}, f.Close()
	}}, nil
}

// DeletePath removes a file or folder.
type DeletePath struct{}

func (DeletePath) Name() string { return "delete_path" }
func (DeletePath) Description() string {
	return "Delete a file or a folder with everything in it. Can be undone."
}
func (DeletePath) Schema() map[string]any {
	return schema(map[string]any{"path": str("file or folder to delete")})
}
func (DeletePath) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ Path string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	p, err := env.absPath(in.Path)
	if err != nil {
		return nil, err
	}
	if err := env.Policy.CheckWrite(p); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(p); err != nil {
		return nil, err
	}
	return &Call{Summary: "delete " + p, Paths: []string{p}, Mutates: true, Run: func(context.Context) (Output, error) {
		return Output{Text: "deleted " + p}, os.RemoveAll(p)
	}}, nil
}

// MovePath moves or renames a file or folder.
type MovePath struct{}

func (MovePath) Name() string { return "move_path" }
func (MovePath) Description() string {
	return "Move or rename a file or folder. Fails if the destination exists. Can be undone."
}
func (MovePath) Schema() map[string]any {
	return schema(map[string]any{"from": str("current path"), "to": str("new path")})
}
func (MovePath) Plan(env *Env, input json.RawMessage) (*Call, error) {
	var in struct{ From, To string }
	if err := decode(input, &in); err != nil {
		return nil, err
	}
	from, err := env.absPath(in.From)
	if err != nil {
		return nil, err
	}
	to, err := env.absPath(in.To)
	if err != nil {
		return nil, err
	}
	for _, p := range []string{from, to} {
		if err := env.Policy.CheckWrite(p); err != nil {
			return nil, err
		}
	}
	if _, err := os.Lstat(from); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(to); err == nil {
		return nil, fmt.Errorf("%s already exists", to)
	}
	return &Call{Summary: fmt.Sprintf("move %s to %s", from, to), Paths: []string{from, highestMissing(to)}, Mutates: true, Run: func(context.Context) (Output, error) {
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return Output{}, err
		}
		return Output{Text: fmt.Sprintf("moved %s to %s", from, to)}, os.Rename(from, to)
	}}, nil
}

// highestMissing returns the top-most ancestor of p that does not exist
// yet, or p itself if its parent exists. Snapshotting that path lets undo
// remove every folder a write created.
func highestMissing(p string) string {
	cur := p
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		if _, err := os.Lstat(parent); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return cur
		}
		cur = parent
	}
}
