package op

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	"github.com/spf13/cobra"
)

// AddCommands adds a command for every operation. "movie.delete" becomes
// delete under movie, which is made if root has none.
func AddCommands(root *cobra.Command, ops []*Op) {
	for _, o := range ops {
		cmd := root
		for _, word := range strings.Split(o.Name, ".") {
			cmd = child(cmd, word)
		}
		o.command(cmd)
	}
}

func child(parent *cobra.Command, word string) *cobra.Command {
	for _, c := range parent.Commands() {
		if c.Name() == word {
			return c
		}
	}
	c := &cobra.Command{Use: word}
	parent.AddCommand(c)
	return c
}

// command makes cmd run the operation. A process runs one command, so flags
// write straight into the input.
func (o *Op) command(cmd *cobra.Command) {
	if cmd.RunE != nil {
		panic(fmt.Sprintf("op %q is defined twice", o.Name))
	}
	in := o.input()
	cmd.Short, cmd.Long = o.Short, o.Long

	var args []field
	least, most := 0, 0
	for _, f := range o.fields {
		if f.noCLI {
			continue
		}
		if f.arg == "" {
			f.addFlag(cmd, in)
			continue
		}
		args = append(args, f)
		most++
		if f.optional {
			cmd.Use += " [" + f.arg + "]"
		} else {
			cmd.Use += " <" + f.arg + ">"
			least++
		}
		if f.rest {
			most = -1
		}
	}
	switch {
	case most < 0:
		cmd.Args = cobra.MinimumNArgs(least)
	case least == most:
		cmd.Args = cobra.ExactArgs(least)
	default:
		cmd.Args = cobra.RangeArgs(least, most)
	}
	asJSON := cmd.Flags().Bool("json", false, "Print the result as JSON")

	cmd.RunE = func(cmd *cobra.Command, given []string) error {
		for i, f := range args {
			if i >= len(given) {
				break
			}
			text := given[i]
			if f.rest {
				text = strings.Join(given[i:], " ")
			}
			if err := f.setText(in, text); err != nil {
				return fmt.Errorf("%s: %w", f.arg, err)
			}
			if err := f.check(in); err != nil {
				return fmt.Errorf("%s: %w", f.arg, err)
			}
		}
		for _, f := range o.fields {
			if f.arg == "" && !f.noCLI && cmd.Flags().Changed(f.flag) {
				if err := f.check(in); err != nil {
					return fmt.Errorf("--%s: %w", f.flag, err)
				}
			}
		}
		// The arguments are fine, so a failure from here on is not about usage.
		cmd.SilenceUsage = true
		out, err := o.run(cmd.Context(), in)
		if err != nil {
			return err
		}
		if *asJSON {
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, Encode(out), "", "  "); err != nil {
				return err
			}
			fmt.Println(pretty.String())
			err = o.render(io.Discard, in, out) // for the exit code
		} else {
			err = o.render(os.Stdout, in, out)
		}
		if errors.Is(err, ErrFound) {
			cmd.SilenceErrors = true
		}
		return err
	}
}

func (f field) addFlag(cmd *cobra.Command, in any) {
	flags := cmd.Flags()
	switch p := f.value(in).Addr().Interface().(type) {
	case *string:
		flags.StringVarP(p, f.flag, f.short, *p, f.doc)
	case *int:
		flags.IntVarP(p, f.flag, f.short, *p, f.doc)
	case *int64:
		flags.Int64VarP(p, f.flag, f.short, *p, f.doc)
	case *bool:
		flags.BoolVarP(p, f.flag, f.short, *p, f.doc)
	case *float64:
		flags.Float64VarP(p, f.flag, f.short, *p, f.doc)
	case *[]string:
		flags.StringSliceVarP(p, f.flag, f.short, *p, f.doc)
	default:
		panic(fmt.Sprintf("flag %s: unsupported type %s", f.flag, reflect.TypeOf(p)))
	}
	if f.required {
		if err := cmd.MarkFlagRequired(f.flag); err != nil {
			panic(err)
		}
	}
}
