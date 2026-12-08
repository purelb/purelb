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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"sigs.k8s.io/yaml"
)

// collectGroups are the API groups whose every resource goes in the bundle.
var collectGroups = []string{"purelb.io", "bgp.purelb.io"}

// collectMetricsPorts are the named container ports serving metrics:
// lbnodeagent and allocator (monitoring), k8gobgp (metrics, gobgp-metrics).
var collectMetricsPorts = map[string]bool{"monitoring": true, "metrics": true, "gobgp-metrics": true}

// collectCommands are the plugin commands whose output goes in the bundle.
var collectCommands = []struct{ name, args string }{
	{"status", "status"},
	{"validate", "validate --live"},
	{"election", "election"},
	{"bgp-sessions", "bgp sessions"},
	{"bgp-dataplane", "bgp dataplane"},
	{"guard", "guard"},
	{"egress-dump", "egress dump"},
}

// collectCommandTimeout bounds each command the bundle runs.
const collectCommandTimeout = 2 * time.Minute

// commandRunner runs the plugin with args, returning its stdout and stderr.
type commandRunner func(ctx context.Context, args []string) ([]byte, error)

// portFetcher reads a pod's metrics on one container port.
type portFetcher func(ctx context.Context, pod v1.Pod, port string) ([]byte, error)

func newCollectCmd(flags *genericclioptions.ConfigFlags) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "collect",
		Short: "Write a support bundle for a bug report",
		Long: `Write a gzipped tar file holding what a PureLB bug report needs: every
purelb.io and bgp.purelb.io object, LoadBalancer Services and Services with
purelb.io annotations, PureLB's Leases, the logs of every container of the
agent and allocator pods (and the previous run's, after a restart), each
pod's metrics, and the output of status, validate --live, election, bgp
sessions, bgp dataplane, guard and egress dump.

Secrets are never read. Every authPassword value is replaced with REDACTED,
and objects lose their last-applied-configuration annotation and
managedFields. A part it can't read is listed in index.txt with its error,
and the rest is still collected. It never overwrites a file.

Logs need get on pods/log, metrics get on pods/proxy, and validate --live
and egress dump create on pods/exec, in the PureLB namespace (see
rbac-sample.yaml).`,
		Example: `  kubectl purelb collect
  kubectl purelb collect -o /tmp/purelb.tgz`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClients(flags)
			if err != nil {
				return err
			}
			self, err := os.Executable()
			if err != nil {
				return fmt.Errorf("finding the plugin binary to run its commands: %w", err)
			}
			now := time.Now().UTC()
			if output == "" {
				output = "purelb-collect-" + now.Format("20060102T150405Z") + ".tgz"
			}
			global := globalArgs(cmd.Root().PersistentFlags())
			run := func(ctx context.Context, args []string) ([]byte, error) {
				return exec.CommandContext(ctx, self, append(args, global...)...).CombinedOutput()
			}
			fetch := func(ctx context.Context, pod v1.Pod, port string) ([]byte, error) {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				body, err := c.core.CoreV1().Pods(pod.Namespace).ProxyGet("http", pod.Name, port, "metrics", nil).DoRaw(ctx)
				return body, proxyError(err, pod.Namespace)
			}
			return runCollect(cmd.Context(), c, collectEnv{
				path: output, at: now, context: kubeContext(flags), run: run, fetch: fetch,
			}, cmd.OutOrStdout(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "", "Bundle file (default purelb-collect-<UTC time>.tgz)")
	return cmd
}

// kubeContext names the kubeconfig context in use.
func kubeContext(flags *genericclioptions.ConfigFlags) string {
	if flags.Context != nil && *flags.Context != "" {
		return *flags.Context
	}
	raw, err := flags.ToRawKubeConfigLoader().RawConfig()
	if err != nil {
		return "unknown"
	}
	return raw.CurrentContext
}

// globalArgs repeats the global flags that were set (kubeconfig, context,
// PureLB's namespace...) for the commands the bundle runs.
func globalArgs(fs *pflag.FlagSet) []string {
	var args []string
	fs.Visit(func(f *pflag.Flag) {
		if s, ok := f.Value.(pflag.SliceValue); ok {
			for _, v := range s.GetSlice() {
				args = append(args, "--"+f.Name+"="+v)
			}
			return
		}
		args = append(args, "--"+f.Name+"="+f.Value.String())
	})
	return args
}

type collectEnv struct {
	path    string
	at      time.Time
	context string
	run     commandRunner
	fetch   portFetcher
}

// bundle writes the tar entries and keeps index.txt's lines.
type bundle struct {
	tw     *tar.Writer
	dir    string
	at     time.Time
	index  []string
	failed int
	err    error // the first write error: it ends the bundle
}

func (b *bundle) add(name string, data []byte) {
	b.addReader(name, int64(len(data)), bytes.NewReader(data))
}

func (b *bundle) addReader(name string, size int64, r io.Reader) {
	if b.err != nil {
		return
	}
	hdr := &tar.Header{Name: b.dir + "/" + name, Mode: 0o644, Size: size, ModTime: b.at, Typeflag: tar.TypeReg}
	if b.err = b.tw.WriteHeader(hdr); b.err != nil {
		return
	}
	_, b.err = io.Copy(b.tw, r)
	b.index = append(b.index, "ok    "+name)
}

func (b *bundle) fail(progress io.Writer, name string, err error) {
	b.failed++
	line := "FAIL  " + name + ": " + err.Error()
	b.index = append(b.index, line)
	fmt.Fprintln(progress, "  "+line)
}

func runCollect(ctx context.Context, c *clients, env collectEnv, out, progress io.Writer) (err error) {
	f, err := os.OpenFile(env.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s exists: collect never overwrites a file", env.path)
	}
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(env.path)
		}
	}()
	gz := gzip.NewWriter(f)
	b := &bundle{tw: tar.NewWriter(gz), dir: "purelb-collect-" + env.at.Format("20060102T150405Z"), at: env.at}

	fmt.Fprintln(progress, "Reading PureLB resources, Services and Leases")
	collectResources(ctx, c, b, progress)
	collectServices(ctx, c, b, progress)
	collectLeases(ctx, c, b, progress)

	pods, perr := listAndCategorizePureLBPods(ctx, c)
	if perr != nil {
		b.fail(progress, "logs, metrics", perr)
	} else {
		all := append(append([]v1.Pod{}, pods.allocator...), pods.lbnodeagent...)
		fmt.Fprintf(progress, "Reading logs and metrics of %d pods\n", len(all))
		for _, p := range all {
			collectLogs(ctx, c, b, progress, p)
		}
		for _, p := range all {
			collectMetrics(ctx, env.fetch, b, progress, p)
		}
	}

	for _, cmd := range collectCommands {
		fmt.Fprintf(progress, "Running %s\n", cmd.args)
		cctx, cancel := context.WithTimeout(ctx, collectCommandTimeout)
		body, rerr := env.run(cctx, strings.Fields(cmd.args))
		cancel()
		name := "commands/" + cmd.name + ".txt"
		b.add(name, body)
		if rerr != nil {
			b.index[len(b.index)-1] = "FAIL  " + name + ": " + rerr.Error()
			b.failed++
			fmt.Fprintf(progress, "  %s: %v\n", cmd.args, rerr)
		}
	}

	items := len(b.index)
	head := fmt.Sprintf("PureLB support bundle\ncollected: %s\nplugin: %s (%s)\ncontext: %s\nnamespace: %s\n%d items, %d failed\n\n",
		env.at.Format(time.RFC3339), version, commit, env.context, purelbNamespace, items, b.failed)
	b.add("index.txt", []byte(head+strings.Join(b.index, "\n")+"\n"))
	if b.err != nil {
		return fmt.Errorf("writing %s: %w", env.path, b.err)
	}
	if err := b.tw.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", env.path, err)
	}
	if err := gz.Close(); err != nil {
		return fmt.Errorf("writing %s: %w", env.path, err)
	}
	fmt.Fprintf(out, "Wrote %s: %d items, %d failed (see index.txt)\n", env.path, items, b.failed)
	return nil
}

// collectResources writes every object of every resource in collectGroups,
// one List per resource.
func collectResources(ctx context.Context, c *clients, b *bundle, progress io.Writer) {
	groups, err := c.core.Discovery().ServerGroups()
	if err != nil {
		b.fail(progress, "resources", fmt.Errorf("discovering API groups: %w", err))
		return
	}
	for _, g := range collectGroups {
		var gv string
		for _, sg := range groups.Groups {
			if sg.Name == g {
				gv = sg.PreferredVersion.GroupVersion
			}
		}
		if gv == "" {
			b.index = append(b.index, "skip  resources/*."+g+": not installed")
			continue
		}
		list, err := c.core.Discovery().ServerResourcesForGroupVersion(gv)
		if err != nil {
			b.fail(progress, "resources/*."+g, err)
			continue
		}
		ver := strings.TrimPrefix(gv, g+"/")
		for _, r := range list.APIResources {
			if strings.Contains(r.Name, "/") || !hasVerb(r.Verbs, "list") {
				continue // a subresource, or nothing to list
			}
			name := "resources/" + r.Name + "." + g + ".yaml"
			objs, err := c.dynamic.Resource(schema.GroupVersionResource{Group: g, Version: ver, Resource: r.Name}).
				List(ctx, metav1.ListOptions{})
			if err != nil {
				b.fail(progress, name, err)
				continue
			}
			items := make([]map[string]any, 0, len(objs.Items))
			for i := range objs.Items {
				items = append(items, sanitize(objs.Items[i].Object))
			}
			addList(b, progress, name, items)
		}
	}
}

func hasVerb(verbs []string, v string) bool {
	for _, x := range verbs {
		if x == v {
			return true
		}
	}
	return false
}

// collectServices writes LoadBalancer Services and Services with a
// purelb.io annotation, in every namespace.
func collectServices(ctx context.Context, c *clients, b *bundle, progress io.Writer) {
	svcs, err := c.core.CoreV1().Services("").List(ctx, metav1.ListOptions{})
	if err != nil {
		b.fail(progress, "services.yaml", err)
		return
	}
	var items []map[string]any
	for i := range svcs.Items {
		s := &svcs.Items[i]
		if s.Spec.Type != v1.ServiceTypeLoadBalancer && !hasPureLBAnnotation(s.Annotations) {
			continue
		}
		if m, ok := typedObject(b, progress, "services.yaml", "Service", s); ok {
			items = append(items, m)
		} else {
			return
		}
	}
	addList(b, progress, "services.yaml", items)
}

func hasPureLBAnnotation(a map[string]string) bool {
	for k := range a {
		if strings.HasPrefix(k, "purelb.io/") {
			return true
		}
	}
	return false
}

// collectLeases writes the Leases in PureLB's namespace.
func collectLeases(ctx context.Context, c *clients, b *bundle, progress io.Writer) {
	leases, err := c.core.CoordinationV1().Leases(purelbNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		b.fail(progress, "leases.yaml", err)
		return
	}
	var items []map[string]any
	for i := range leases.Items {
		m, ok := typedObject(b, progress, "leases.yaml", "Lease", &leases.Items[i])
		if !ok {
			return
		}
		m["apiVersion"] = "coordination.k8s.io/v1"
		items = append(items, m)
	}
	addList(b, progress, "leases.yaml", items)
}

// typedObject converts a typed object for the bundle: a List's items carry
// no apiVersion or kind, so they are set here.
func typedObject(b *bundle, progress io.Writer, name, kind string, obj any) (map[string]any, bool) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		b.fail(progress, name, err)
		return nil, false
	}
	m["apiVersion"], m["kind"] = "v1", kind
	return sanitize(m), true
}

func addList(b *bundle, progress io.Writer, name string, items []map[string]any) {
	if items == nil {
		items = []map[string]any{}
	}
	data, err := yaml.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	if err != nil {
		b.fail(progress, name, err)
		return
	}
	b.add(name, data)
}

// sanitize drops what a bundle mustn't or needn't carry: managedFields, and
// the last-applied-configuration annotation, which repeats the object's
// spec, passwords included; and it redacts every authPassword (k8gobgp's
// deprecated inline BGP password).
func sanitize(obj map[string]any) map[string]any {
	if md, ok := obj["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
		if a, ok := md["annotations"].(map[string]any); ok {
			delete(a, "kubectl.kubernetes.io/last-applied-configuration")
			if len(a) == 0 {
				delete(md, "annotations")
			}
		}
	}
	redact(obj)
	return obj
}

func redact(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if k == "authPassword" {
				if s, ok := x.(string); ok && s != "" {
					t[k] = "REDACTED"
				}
				continue
			}
			redact(x)
		}
	case []any:
		for _, x := range t {
			redact(x)
		}
	}
}

// collectLogs writes each container's log, and its previous run's when it
// has restarted. Logs go through a temporary file, so a large one isn't
// held in memory.
func collectLogs(ctx context.Context, c *clients, b *bundle, progress io.Writer, p v1.Pod) {
	restarted := map[string]bool{}
	for _, s := range p.Status.ContainerStatuses {
		restarted[s.Name] = s.RestartCount > 0
	}
	for _, ct := range p.Spec.Containers {
		collectLog(ctx, c, b, progress, p, ct.Name, false)
		if restarted[ct.Name] {
			collectLog(ctx, c, b, progress, p, ct.Name, true)
		}
	}
}

func collectLog(ctx context.Context, c *clients, b *bundle, progress io.Writer, p v1.Pod, container string, previous bool) {
	name := "logs/" + p.Name + "/" + container + ".log"
	if previous {
		name = "logs/" + p.Name + "/" + container + ".previous.log"
	}
	rc, err := c.core.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &v1.PodLogOptions{Container: container, Previous: previous}).Stream(ctx)
	if err != nil {
		b.fail(progress, name, err)
		return
	}
	defer rc.Close()
	tmp, err := os.CreateTemp("", "purelb-collect-log-")
	if err != nil {
		b.fail(progress, name, err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	size, err := io.Copy(tmp, rc)
	if err != nil {
		b.fail(progress, name, err)
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		b.fail(progress, name, err)
		return
	}
	b.addReader(name, size, tmp)
}

// collectMetrics writes each named metrics port's /metrics.
func collectMetrics(ctx context.Context, fetch portFetcher, b *bundle, progress io.Writer, p v1.Pod) {
	for _, ct := range p.Spec.Containers {
		for _, port := range ct.Ports {
			if !collectMetricsPorts[port.Name] {
				continue
			}
			name := "metrics/" + p.Name + "/" + port.Name + ".txt"
			body, err := fetch(ctx, p, fmt.Sprint(port.ContainerPort))
			if err != nil {
				b.fail(progress, name, err)
				continue
			}
			b.add(name, body)
		}
	}
}
