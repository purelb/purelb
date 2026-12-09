// Copyright 2026 Acnodal Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// mutateOpts are the flags every command that changes the cluster takes:
// --dry-run prints the change and makes none, more than one object needs a
// prompt or --yes, the command waits up to --timeout for the result, and
// --debug prints each API call and decision.
type mutateOpts struct {
	dryRun  bool
	yes     bool
	timeout time.Duration
	debug   bool
	// errOut receives --debug lines.
	errOut io.Writer
}

func (o *mutateOpts) addFlags(cmd *cobra.Command, timeout time.Duration) {
	cmd.Flags().BoolVar(&o.dryRun, "dry-run", false, "Print what would change, and change nothing")
	cmd.Flags().BoolVar(&o.yes, "yes", false, "Don't ask before changing more than one object")
	cmd.Flags().DurationVar(&o.timeout, "timeout", timeout, "How long to wait for the result")
	cmd.Flags().BoolVar(&o.debug, "debug", false, "Print each API call and decision")
}

// confirm asks before a change to more than one object. Without a terminal
// there is no one to ask, so it takes --yes.
func (o *mutateOpts) confirm(in io.Reader, out io.Writer, isTTY bool, n int, what string) error {
	if n <= 1 {
		return nil
	}
	return o.confirmAny(in, out, isTTY, n, what)
}

// confirmAny asks before any change, even to one object.
func (o *mutateOpts) confirmAny(in io.Reader, out io.Writer, isTTY bool, n int, what string) error {
	if o.yes || o.dryRun {
		return nil
	}
	if !isTTY {
		return fmt.Errorf("this changes %d %s: confirm with --yes", n, what)
	}
	fmt.Fprintf(out, "Change %d %s? [y/N] ", n, what)
	answer, _ := bufio.NewReader(in).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}
	return errors.New("cancelled: nothing changed")
}

func (o *mutateOpts) debugf(format string, a ...any) {
	if o.debug && o.errOut != nil {
		fmt.Fprintf(o.errOut, "debug: "+format+"\n", a...)
	}
}

// waitFor calls done every poll until it reports true, returns an error, or
// timeout passes.
func waitFor(ctx context.Context, timeout, poll time.Duration, done func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	for {
		ok, err := done()
		if err != nil || ok {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("not within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}
