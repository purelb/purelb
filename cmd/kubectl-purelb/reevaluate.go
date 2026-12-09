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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

// reevaluatePoll is how often reevaluate checks whether the allocator has
// processed its Services.
var reevaluatePoll = time.Second

func newReevaluateCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	opts := mutateOpts{errOut: os.Stderr}
	var group string
	cmd := &cobra.Command{
		Use:   "reevaluate (<namespace/name>... | --service-group <name>)",
		Short: "Move Services to their ServiceGroup's current pools",
		Long: `Set purelb.io/re-evaluate on Services and wait for the allocator to process
them. An address that no pool of the Service's ServiceGroup contains any more is
released and allocated again; addresses still inside the pools are kept.

Services that share an address (purelb.io/allow-shared-ip) are re-evaluated
together, since the address moves for each Service separately. Pinned Services
(purelb.io/addresses or spec.loadBalancerIP) and Services of an external IPAM
ServiceGroup are skipped: re-evaluate never moves them.

--service-group selects every LoadBalancer Service, in any namespace, that names
the group or has addresses from it.`,
		Example: `  kubectl purelb services reevaluate shop/web
  kubectl purelb services reevaluate --service-group default --dry-run`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 0) == (group == "") {
				return fmt.Errorf("give Services (namespace/name) or --service-group, not both")
			}
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			return runReevaluate(cmd.Context(), c, os.Stdin, os.Stdout,
				term.IsTerminal(int(os.Stdin.Fd())), args, group, opts)
		},
	}
	cmd.Flags().StringVar(&group, "service-group", "", "Every Service that names this ServiceGroup or has addresses from it")
	opts.addFlags(cmd, 60*time.Second)
	return cmd
}

// reevalTarget is one Service reevaluate sets the annotation on.
type reevalTarget struct {
	svc    *v1.Service
	reason string // why it is in the set when not selected directly
}

func runReevaluate(ctx context.Context, c *clients, in io.Reader, out io.Writer, isTTY bool,
	names []string, group string, opts mutateOpts) error {
	list, err := c.core.CoreV1().Services("").List(ctx, metav1.ListOptions{FieldSelector: svcFieldSelector})
	if err != nil {
		return fmt.Errorf("listing services: %w", err)
	}
	sgs, err := c.dynamic.Resource(gvrServiceGroups).Namespace(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("listing ServiceGroups: %w", err)
	}
	external := map[string]bool{}
	for _, sg := range sgs.Items {
		_, ok, _ := unstructured.NestedFieldNoCopy(sg.Object, "spec", "external")
		external[sg.GetName()] = ok
	}

	byName := map[string]*v1.Service{}
	for i := range list.Items {
		s := &list.Items[i]
		byName[s.Namespace+"/"+s.Name] = s
	}

	// Select.
	selected := map[string]*reevalTarget{}
	for _, n := range names {
		if !strings.Contains(n, "/") {
			return fmt.Errorf("%q: give the Service as namespace/name", n)
		}
		s, ok := byName[n]
		if !ok {
			return fmt.Errorf("%s: no LoadBalancer Service by that name", n)
		}
		selected[n] = &reevalTarget{svc: s}
	}
	if group != "" {
		for n, s := range byName {
			if s.Annotations[annotationServiceGroup] == group || slices.Contains(allocatedFrom(s), group) {
				opts.debugf("%s: uses ServiceGroup %s", n, group)
				selected[n] = &reevalTarget{svc: s}
			}
		}
		if len(selected) == 0 {
			fmt.Fprintf(out, "No LoadBalancer Service uses ServiceGroup %s: nothing to do\n", group)
			return nil
		}
	}

	// Add the Services sharing an address with one in the set, until
	// nothing more is added.
	for added := true; added; {
		added = false
		for n, t := range selected {
			key := t.svc.Annotations[annotationSharing]
			if key == "" {
				continue
			}
			for m, s := range byName {
				if _, in := selected[m]; in || s.Annotations[annotationSharing] != key {
					continue
				}
				if ip := commonAddress(t.svc, s); ip != "" {
					opts.debugf("%s: shares %s with %s", m, ip, n)
					selected[m] = &reevalTarget{svc: s, reason: fmt.Sprintf("shares %s with %s", ip, n)}
					added = true
				}
			}
		}
	}

	// Skip what re-evaluate never moves.
	var todo []*reevalTarget
	var skipped []string
	for _, n := range sortedKeys(selected) {
		t := selected[n]
		switch {
		case t.svc.Annotations[annotationAddresses] != "" || t.svc.Spec.LoadBalancerIP != "":
			skipped = append(skipped, n+": pinned (purelb.io/addresses or spec.loadBalancerIP); re-evaluate never moves it")
		case external[serviceGroupOf(t.svc)]:
			skipped = append(skipped, n+": ServiceGroup "+serviceGroupOf(t.svc)+" is an external IPAM; re-evaluate never moves it")
		default:
			todo = append(todo, t)
		}
	}

	if len(todo) > 0 {
		fmt.Fprintf(out, "Re-evaluate %d Service(s):\n", len(todo))
		for _, t := range todo {
			line := fmt.Sprintf("  %s/%s  %s", t.svc.Namespace, t.svc.Name, orNone(strings.Join(ingressIPs(t.svc), ", ")))
			if t.reason != "" {
				line += "  (" + t.reason + ")"
			}
			fmt.Fprintln(out, line)
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintln(out, "Skipped:")
		for _, s := range skipped {
			fmt.Fprintln(out, "  "+s)
		}
	}
	if len(todo) == 0 {
		return nil
	}
	if opts.dryRun {
		fmt.Fprintln(out, "Dry run: nothing changed.")
		return nil
	}
	if err := opts.confirm(in, out, isTTY, len(todo), "Services"); err != nil {
		return err
	}

	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{annotationReEvaluate: "true"}}})
	for _, t := range todo {
		opts.debugf("PATCH services %s/%s %s", t.svc.Namespace, t.svc.Name, patch)
		if _, err := c.core.CoreV1().Services(t.svc.Namespace).Patch(ctx, t.svc.Name,
			types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("annotating %s/%s: %w", t.svc.Namespace, t.svc.Name, err)
		}
	}

	// The allocator writes the Service's status before it removes the
	// annotation, so once the annotation is gone the status is the result.
	after := map[string]*v1.Service{}
	deadline := time.Now().Add(opts.timeout)
	for len(after) < len(todo) && time.Now().Before(deadline) {
		for _, t := range todo {
			n := t.svc.Namespace + "/" + t.svc.Name
			if after[n] != nil {
				continue
			}
			s, err := c.core.CoreV1().Services(t.svc.Namespace).Get(ctx, t.svc.Name, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("reading %s: %w", n, err)
			}
			if _, pending := s.Annotations[annotationReEvaluate]; !pending {
				opts.debugf("%s: processed by the allocator", n)
				after[n] = s
			}
		}
		if len(after) < len(todo) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(reevaluatePoll):
			}
		}
	}

	w := tableWriter(out)
	fmt.Fprintln(w, "SERVICE\tFAMILY\tBEFORE\tAFTER\tRESULT")
	var failed []string
	for _, t := range todo {
		n := t.svc.Namespace + "/" + t.svc.Name
		s := after[n]
		if s == nil {
			fmt.Fprintf(w, "%s\t\t%s\t\tnot processed\n", n, orNone(strings.Join(ingressIPs(t.svc), ", ")))
			failed = append(failed, n+": the allocator didn't process it within "+opts.timeout.String())
			continue
		}
		for _, fam := range serviceFamilies(s) {
			before, now := familyIPs(t.svc, fam), familyIPs(s, fam)
			result := "kept"
			switch {
			case len(now) == 0:
				result = "no address"
				failed = append(failed, fmt.Sprintf("%s: no %s address (kubectl describe service -n %s %s)", n, fam, s.Namespace, s.Name))
			case !slices.Equal(before, now):
				result = "moved"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", n, fam, orNone(strings.Join(before, ", ")),
				orNone(strings.Join(now, ", ")), result)
		}
	}
	w.Flush()
	if len(failed) > 0 {
		return fmt.Errorf("%s", strings.Join(failed, "; "))
	}
	return nil
}

// allocatedFrom is purelb.io/allocated-from's ServiceGroups: one, or a
// comma and space separated list for a multi-pool Service.
func allocatedFrom(s *v1.Service) []string {
	var out []string
	for _, g := range strings.Split(s.Annotations[annotationAllocatedFrom], ",") {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

// serviceGroupOf is the ServiceGroup a Service names, or else the one its
// addresses came from.
func serviceGroupOf(s *v1.Service) string {
	if g := s.Annotations[annotationServiceGroup]; g != "" {
		return g
	}
	if g := allocatedFrom(s); len(g) > 0 {
		return g[0]
	}
	return ""
}

func ingressIPs(s *v1.Service) []string {
	var out []string
	for _, in := range s.Status.LoadBalancer.Ingress {
		if in.IP != "" {
			out = append(out, in.IP)
		}
	}
	return out
}

// commonAddress is an address both Services have, or "".
func commonAddress(a, b *v1.Service) string {
	for _, ip := range ingressIPs(a) {
		if slices.Contains(ingressIPs(b), ip) {
			return ip
		}
	}
	return ""
}

// serviceFamilies are the families the Service asks for, or those of its
// addresses when the spec doesn't say.
func serviceFamilies(s *v1.Service) []string {
	var out []string
	for _, f := range s.Spec.IPFamilies {
		out = append(out, string(f))
	}
	if len(out) > 0 {
		return out
	}
	for _, fam := range []string{string(v1.IPv4Protocol), string(v1.IPv6Protocol)} {
		if len(familyIPs(s, fam)) > 0 {
			out = append(out, fam)
		}
	}
	return out
}

func familyIPs(s *v1.Service, fam string) []string {
	var out []string
	for _, ip := range ingressIPs(s) {
		p := net.ParseIP(ip)
		if p == nil {
			continue
		}
		if (p.To4() != nil) == (fam == string(v1.IPv4Protocol)) {
			out = append(out, ip)
		}
	}
	sort.Strings(out)
	return out
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
