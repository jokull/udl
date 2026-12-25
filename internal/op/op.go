// Package op defines an operation once and offers it as a CLI command and an
// MCP tool. The input struct is the single description of the arguments: its
// tags give flags, positional arguments, limits and help, and its JSON schema.
package op

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"
)

// Class says what an operation does to the world. It has no default: every
// definition must choose.
type Class int

const (
	Read    Class = iota + 1 // changes nothing
	Change                   // changes state, loses nothing that matters
	Destroy                  // deletes files, or records that cannot be rebuilt
)

// Def is one operation.
//
// An input with an Execute field is a dry run until Execute is set. Destroy
// operations must have one, or say in NoPlan why they act at once.
type Def[In, Out any] struct {
	Name  string // "movie.delete": the command, and with underscores the tool
	Short string // one line
	Long  string // more help, optional
	Class Class

	NoPlan string

	// Remote offers the operation over MCP, which strangers can reach. It may
	// refuse or rewrite the input. Leave it nil to keep an operation local.
	Remote func(*In) error
	// Timeout bounds a remote call. Default 2 minutes.
	Timeout time.Duration

	Run func(context.Context, *In) (*Out, error)
	// Render prints the result for people. It may return ErrFound.
	Render func(io.Writer, *In, *Out) error
}

// AsIs offers an operation over MCP with the input unchanged.
func AsIs[In any](*In) error { return nil }

// ErrFound makes the command exit with 1 after printing, for checks that found
// something. It is not a failure.
var ErrFound = errors.New("found problems")

// Op is a Def with its types erased.
type Op struct {
	Name, Short, Long string
	Class             Class
	Remote            bool
	Timeout           time.Duration

	// Output is the type of the result.
	Output reflect.Type

	fields  []field
	newIn   func() any
	run     func(context.Context, any) (any, error)
	allow   func(any) error
	render  func(io.Writer, any, any) error
	planned bool
}

// New checks a definition and panics when it is wrong: a bad one must not
// survive the first test run.
func New[In, Out any](d Def[In, Out]) *Op {
	o := &Op{
		Name: d.Name, Short: d.Short, Long: d.Long, Class: d.Class,
		Remote: d.Remote != nil, Timeout: d.Timeout,
		Output: reflect.TypeFor[Out](),
		fields: fieldsOf[In](d.Name),
		newIn:  func() any { return new(In) },
		run: func(ctx context.Context, in any) (any, error) {
			out, err := d.Run(ctx, in.(*In))
			if err != nil {
				return nil, err
			}
			return out, nil
		},
		render: func(w io.Writer, in, out any) error { return d.Render(w, in.(*In), out.(*Out)) },
	}
	if d.Remote != nil {
		o.allow = func(in any) error { return d.Remote(in.(*In)) }
	}
	if o.Timeout == 0 {
		o.Timeout = 2 * time.Minute
	}
	for _, f := range o.fields {
		o.planned = o.planned || f.name == "execute"
	}
	switch {
	case d.Name == "" || d.Short == "" || d.Run == nil || d.Render == nil:
		panic(fmt.Sprintf("op %q: Name, Short, Run and Render are required", d.Name))
	case d.Class < Read || d.Class > Destroy:
		panic(fmt.Sprintf("op %q: Class is required", d.Name))
	case d.Class == Read && o.planned:
		panic(fmt.Sprintf("op %q: reads, but has an Execute field", d.Name))
	case d.Class == Destroy && !o.planned && d.NoPlan == "":
		panic(fmt.Sprintf("op %q: destroys without an Execute field or a NoPlan reason", d.Name))
	}
	return o
}

// ToolName is the operation's name over MCP.
func (o *Op) ToolName() string {
	return strings.NewReplacer(".", "_", "-", "_").Replace(o.Name)
}

// Planned reports whether the operation is a dry run until execute is set.
func (o *Op) Planned() bool { return o.planned }

// Description is the help a remote caller sees.
func (o *Op) Description() string {
	text := o.Short + "."
	if o.planned {
		text += " Returns what it would do and changes nothing, unless execute is true."
	}
	if o.Long != "" {
		text += "\n\n" + o.Long
	}
	return text
}

// input returns a new input with its defaults.
func (o *Op) input() any {
	in := o.newIn()
	for _, f := range o.fields {
		if f.def != "" {
			if err := f.setText(in, f.def); err != nil {
				panic(fmt.Sprintf("op %q: default of %s: %v", o.Name, f.name, err))
			}
		}
	}
	return in
}

// Call runs the operation for a remote caller, with its arguments as JSON.
// The text is what the command prints; data is the same result as JSON.
func (o *Op) Call(ctx context.Context, args []byte) (text string, data []byte, err error) {
	if !o.Remote {
		return "", nil, fmt.Errorf("%s is not available here", o.Name)
	}
	in := o.input()
	if err := decode(o.fields, in, args); err != nil {
		return "", nil, err
	}
	if err := o.allow(in); err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	out, err := o.run(ctx, in)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	if err := o.render(&b, in, out); err != nil && !errors.Is(err, ErrFound) {
		return "", nil, err
	}
	return b.String(), Encode(out), nil
}
