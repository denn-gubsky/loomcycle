package dockerfilter

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// rebuilt decodes body into a canonical struct (canon.go) and returns the
// re-encoded struct, the only bytes the daemon gets.
func rebuilt(body []byte, into any) ([]byte, error) {
	if err := decodeCanonical(body, into); err != nil {
		return nil, err
	}
	return json.Marshal(into)
}

// why turns a canon refusal into its reason.
func why(err error) string {
	return strings.TrimPrefix(err.Error(), errRefused.Error()+": ")
}

func (f *Filter) nameRE() *regexp.Regexp {
	return regexp.MustCompile(`^` + regexp.QuoteMeta(engine.NamePrefix(f.scope.WorkerKey)) + nameRest)
}

// create is POST /containers/create (RFC HJ §2.2).
func (f *Filter) create(ctx context.Context, q url.Values, body []byte) (*forward, *refusal, error) {
	const m = http.MethodPost
	// The engine names every container it makes, as this worker's; such a
	// name is never hex, so never an Id prefix.
	if name := q.Get("name"); !f.nameRE().MatchString(name) {
		return nil, deny(m, "name %q: only %s*", name, engine.NamePrefix(f.scope.WorkerKey)), nil
	}
	var b createBody
	out, err := rebuilt(body, &b)
	if err != nil {
		return nil, deny(m, "%s", why(err)), nil
	}
	if w, err := f.createRefusal(ctx, &b); err != nil || w != "" {
		if w != "" {
			return nil, deny(m, "%s", w), nil
		}
		return nil, nil, err
	}
	return &forward{path: f.prefix + "/containers/create", query: pick(q, "name"), body: out, json: true,
		after: func(resp []byte) { f.recordID(f.containers, resp) }}, nil, nil
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func isTrue(p *bool) bool   { return p != nil && *p }
func nonZero(p *int64) bool { return p != nil && *p != 0 }

// createRefusal is why a create is refused, "" when it is not.
func (f *Filter) createRefusal(ctx context.Context, b *createBody) (string, error) {
	if !slices.Contains(f.scope.Images, str(b.Image)) {
		return "image " + str(b.Image) + ": only the session or gateway image", nil
	}
	if str(b.User) != f.scope.User {
		return "user " + str(b.User) + ": only " + f.scope.User, nil
	}
	if str(b.Hostname) != "" || str(b.Domainname) != "" {
		return "hostname", nil
	}
	if len(b.Entrypoint) != 0 {
		return "entrypoint", nil
	}
	if len(b.Volumes) != 0 {
		return "anonymous volumes", nil
	}
	if w := f.labels(b.Labels); w != "" {
		return w, nil
	}
	h := b.HostConfig
	if h == nil {
		return "no HostConfig", nil
	}
	if w := hostRefusal(h, f.scope); w != "" {
		return w, nil
	}
	for _, bind := range h.Binds {
		if w := f.checkBind(bind); w != "" {
			return w, nil
		}
	}
	return f.networkRefusal(ctx, h, b.NetworkingConfig)
}

// labels requires this worker's label and allows only the engine's own.
func (f *Filter) labels(l map[string]string) string {
	if l[engine.LabelWorker] != f.scope.WorkerKey {
		return "the " + engine.LabelWorker + "=" + f.scope.WorkerKey + " label is required"
	}
	for k := range l {
		if !strings.HasPrefix(k, "loomcycle.workspace") {
			return "label " + k
		}
	}
	return ""
}

// hostRefusal checks a create's HostConfig against what the engine sets
// (hardening() and the gateway's arguments): every other value is refused.
func hostRefusal(h *hostConfig, s engine.DockerFilterScope) string {
	switch {
	case isTrue(h.Privileged):
		return "privileged"
	case len(h.CapAdd) != 0:
		return "cap_add"
	case !slices.ContainsFunc(h.CapDrop, func(c string) bool { return strings.EqualFold(c, "ALL") }):
		return "cap_drop ALL is required"
	case len(h.SecurityOpt) == 0 || slices.ContainsFunc(h.SecurityOpt, func(o string) bool { return o != "no-new-privileges" }):
		return "security_opt: no-new-privileges only"
	case !isTrue(h.ReadonlyRootfs):
		return "a read-only root is required"
	case h.MaskedPaths != nil:
		return "MaskedPaths"
	case h.ReadonlyPaths != nil:
		return "ReadonlyPaths"
	case str(h.CgroupParent) != "", str(h.Isolation) != "", str(h.ContainerIDFile) != "", str(h.VolumeDriver) != "":
		return "cgroup parent, isolation, id file or volume driver"
	case h.RestartPolicy != nil && ((str(h.RestartPolicy.Name) != "" && str(h.RestartPolicy.Name) != "no") || nonZero(h.RestartPolicy.MaximumRetryCount)):
		// A daemon restart would mount the binds again without the start
		// check (§3.2).
		return "restart policy " + str(h.RestartPolicy.Name)
	case h.LogConfig != nil && (!slices.Contains([]string{"", "json-file", "local"}, str(h.LogConfig.Type)) || len(h.LogConfig.Config) != 0):
		return "log driver " + str(h.LogConfig.Type)
	case isTrue(h.PublishAllPorts), len(h.PortBindings) != 0:
		return "published ports"
	case isTrue(h.OomKillDisable), nonZero(h.OomScoreAdj):
		return "oom settings"
	case len(h.Devices) != 0, len(h.DeviceCgroupRules) != 0, len(h.DeviceRequests) != 0:
		return "devices"
	case len(h.VolumesFrom) != 0, len(h.Links) != 0, len(h.ExtraHosts) != 0, len(h.GroupAdd) != 0:
		return "volumes from, links, extra hosts or groups"
	case len(h.DNSOptions) != 0, len(h.DNSSearch) != 0, slices.ContainsFunc(h.DNS, func(d string) bool { return d != "127.0.0.1" }):
		return "dns settings"
	case len(h.Ulimits) != 0:
		return "ulimits"
	case str(h.Runtime) != s.Runtime:
		return "runtime " + str(h.Runtime) + ": only the worker's (" + s.Runtime + ")"
	case h.Memory == nil || *h.Memory <= 0 || h.PidsLimit == nil || *h.PidsLimit <= 0 || h.NanoCPUs == nil || *h.NanoCPUs <= 0:
		return "memory, pids and cpu limits are required"
	case h.MemorySwap == nil || *h.MemorySwap != *h.Memory:
		return "swap beyond the memory limit"
	case h.MemorySwappiness != nil && *h.MemorySwappiness != -1:
		return "memory swappiness"
	case nonZero(h.CPUShares), nonZero(h.CPUPeriod), nonZero(h.CPUQuota), nonZero(h.CPURealtimePeriod), nonZero(h.CPURealtimeRuntime),
		nonZero(h.CPUCount), nonZero(h.CPUPercent), nonZero(h.MemoryReservation), nonZero(h.ShmSize),
		str(h.CpusetCpus) != "", str(h.CpusetMems) != "":
		return "cpu or memory settings the engine does not set"
	case h.BlkioWeight != nil && *h.BlkioWeight != 0, len(h.BlkioWeightDevice) != 0, len(h.BlkioDeviceReadBps) != 0,
		len(h.BlkioDeviceWriteBps) != 0, len(h.BlkioDeviceReadIOps) != 0, len(h.BlkioDeviceWriteIOps) != 0,
		h.IOMaximumIOps != nil && *h.IOMaximumIOps != 0, h.IOMaximumBandwidth != nil && *h.IOMaximumBandwidth != 0:
		return "block io settings"
	}
	for k, v := range map[string]*string{"PidMode": h.PidMode, "IpcMode": h.IpcMode, "UTSMode": h.UTSMode, "UsernsMode": h.UsernsMode, "CgroupnsMode": h.CgroupnsMode, "Cgroup": h.Cgroup} {
		if str(v) != "" && str(v) != "private" {
			return k + " " + str(v)
		}
	}
	for k := range h.Sysctls {
		if k != "net.ipv4.ip_unprivileged_port_start" {
			return "sysctl " + k
		}
	}
	return ""
}

// checkBind is why a bind is refused, "" when it is not (RFC HJ §2.2,
// §3.2): a host path, normalised, below a bind root, read-only or
// read-write, and resolving to itself here, where the bind roots are
// mounted at the same path, so it holds no link the worker planted.
func (f *Filter) checkBind(bind string) string {
	parts := strings.Split(bind, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "bind " + bind + ": src:dst[:ro|rw] only"
	}
	src, dst := parts[0], parts[1]
	if len(parts) == 3 && parts[2] != "ro" && parts[2] != "rw" {
		return "bind " + src + ": mode " + parts[2]
	}
	if !filepath.IsAbs(src) || filepath.Clean(src) != src || !filepath.IsAbs(dst) || filepath.Clean(dst) != dst {
		return "bind " + src + ": only a normalised host path"
	}
	if !slices.ContainsFunc(f.bindRoots, func(r string) bool { return strings.HasPrefix(src, r+string(filepath.Separator)) }) {
		return "bind " + src + ": only under " + strings.Join(f.bindRoots, " or ")
	}
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "bind " + src + ": does not exist"
		}
		return "bind " + src + ": cannot resolve it"
	}
	if real != src {
		return "bind " + src + ": a link (to " + real + ")"
	}
	return ""
}

// networkRefusal checks a create's network: none, or one loomws network of
// this worker's, whose endpoint carries only aliases (RFC HJ §3.5).
func (f *Filter) networkRefusal(ctx context.Context, h *hostConfig, nc *networkingConfig) (string, error) {
	mode := str(h.NetworkMode)
	var eps map[string]*endpointSettings
	if nc != nil {
		eps = nc.EndpointsConfig
	}
	if mode == "none" {
		if len(eps) != 0 {
			return "an endpoint on a container with no network", nil
		}
		return "", nil
	}
	if !strings.HasPrefix(mode, engine.NamePrefix(f.scope.WorkerKey)) {
		return "network " + mode + ": only none or a network of this worker", nil
	}
	_, found, owned, err := f.network(ctx, mode)
	if err != nil {
		return "", err
	}
	if !found || !owned {
		return "network " + mode + ": not one this worker made", nil
	}
	for name, ep := range eps {
		if name != mode {
			return "endpoint " + name + ": only the container's own network", nil
		}
		if ep == nil {
			continue
		}
		if w := endpointRefusal(ep); w != "" {
			return "endpoint " + name + ": " + w, nil
		}
	}
	return "", nil
}

func endpointRefusal(ep *endpointSettings) string {
	switch {
	case len(ep.IPAMConfig) != 0:
		return "IPAMConfig"
	case len(ep.Links) != 0:
		return "Links"
	case len(ep.DriverOpts) != 0:
		return "DriverOpts"
	case nonZero(ep.GwPriority):
		return "GwPriority"
	case str(ep.NetworkID) != "":
		return "NetworkID"
	case str(ep.EndpointID) != "", str(ep.Gateway) != "", str(ep.IPAddress) != "", str(ep.MacAddress) != "",
		nonZero(ep.IPPrefixLen), str(ep.IPv6Gateway) != "", str(ep.GlobalIPv6Address) != "", nonZero(ep.GlobalIPv6PrefixLen):
		return "an address"
	case len(ep.DNSNames) != 0:
		return "DNSNames"
	}
	for _, a := range ep.Aliases {
		if !refRE.MatchString(a) {
			return "alias " + a
		}
	}
	return ""
}

// execCreate is POST /containers/{id}/exec: in the worker's container, not
// privileged, as the session's user (an empty User is the container's, which
// the create held to it).
func (f *Filter) execCreate(ctx context.Context, ref string, body []byte) (*forward, *refusal, error) {
	const m = http.MethodPost
	in, found, owned, err := f.container(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, missing("container", ref), nil
	}
	if !owned {
		return nil, deny(m, "not a worker container"), nil
	}
	var b execBody
	out, err := rebuilt(body, &b)
	if err != nil {
		return nil, deny(m, "%s", why(err)), nil
	}
	if isTrue(b.Privileged) || (str(b.User) != "" && str(b.User) != f.scope.User) || str(b.DetachKeys) != "" {
		return nil, deny(m, "exec: not privileged, not as another user"), nil
	}
	return &forward{path: f.prefix + "/containers/" + in.ID + "/exec", body: out, json: true}, nil, nil
}

// containerOp is every other container request on one container.
func (f *Filter) containerOp(ctx context.Context, m string, seg []string, q url.Values, body []byte) (*forward, *refusal, error) {
	ref, op := seg[1], ""
	if len(seg) == 3 {
		op = seg[2]
	}
	allowed := (op == "" && m == http.MethodDelete) ||
		((op == "json" || op == "logs") && m == http.MethodGet) ||
		(slices.Contains([]string{"start", "wait", "kill", "stop", "attach", "resize"}, op) && m == http.MethodPost)
	if !allowed {
		return nil, deny(m, "%s container %s", m, op), nil
	}
	// No body: before API 1.24 start took a HostConfig, and none of these
	// takes anything now.
	if len(body) != 0 && string(body) != "{}" {
		return nil, deny(m, "a body on a container %s", op), nil
	}
	in, found, owned, err := f.container(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, missing("container", ref), nil
	}
	if !owned {
		return nil, deny(m, "not a worker container"), nil
	}
	if op == "start" {
		// Checked again: a link could have been planted since the create.
		for _, b := range in.HostConfig.Binds {
			if w := f.checkBind(b); w != "" {
				return nil, deny(m, "%s", w), nil
			}
		}
	}
	path := f.prefix + "/containers/" + in.ID
	if op != "" {
		path += "/" + op
	}
	fw := &forward{path: path, query: pick(q, queryKeys(m, "", seg)...), hijack: op == "attach"}
	if op == "" {
		id := in.ID
		fw.after = func([]byte) { f.forget(f.containers, id) }
	}
	return fw, nil, nil
}

// execOp is start, inspect or resize of an exec instance of a worker
// container.
func (f *Filter) execOp(ctx context.Context, m string, seg []string, q url.Values, body []byte) (*forward, *refusal, error) {
	ref, op := seg[1], seg[2]
	if (op == "json") != (m == http.MethodGet) || (m != http.MethodGet && m != http.MethodPost) {
		return nil, deny(m, "%s exec %s", m, op), nil
	}
	id, found, owned, err := f.exec(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, missing("exec instance", ref), nil
	}
	if !owned {
		return nil, deny(m, "not an exec of a worker container"), nil
	}
	fw := &forward{path: f.prefix + "/exec/" + id + "/" + op, query: pick(q, queryKeys(m, "", seg)...), hijack: op == "start"}
	switch {
	case op == "start":
		var b execStartBody
		out, err := rebuilt(body, &b)
		if err != nil {
			return nil, deny(m, "%s", why(err)), nil
		}
		fw.body, fw.json = out, true
	case len(body) != 0:
		return nil, deny(m, "a body on exec %s", op), nil
	}
	return fw, nil, nil
}

// networkCreate is POST /networks/create: internal, named and labelled as
// this worker's, the bridge driver, the daemon's own addresses.
func (f *Filter) networkCreate(body []byte) (*forward, *refusal, error) {
	const m = http.MethodPost
	var b networkBody
	out, err := rebuilt(body, &b)
	if err != nil {
		return nil, deny(m, "%s", why(err)), nil
	}
	if w := f.networkCreateRefusal(&b); w != "" {
		return nil, deny(m, "%s", w), nil
	}
	return &forward{path: f.prefix + "/networks/create", body: out, json: true,
		after: func(resp []byte) { f.recordID(f.networks, resp) }}, nil, nil
}

func (f *Filter) networkCreateRefusal(b *networkBody) string {
	switch {
	case !f.nameRE().MatchString(str(b.Name)):
		return "network name " + str(b.Name) + ": only " + engine.NamePrefix(f.scope.WorkerKey) + "*"
	case !isTrue(b.Internal):
		return "only an internal network"
	case str(b.Driver) != "" && str(b.Driver) != "bridge":
		return "driver " + str(b.Driver)
	case str(b.Scope) != "" && str(b.Scope) != "local", isTrue(b.Attachable), isTrue(b.Ingress), isTrue(b.ConfigOnly), len(b.ConfigFrom) != 0:
		return "swarm options"
	case b.IPAM != nil && ((str(b.IPAM.Driver) != "" && str(b.IPAM.Driver) != "default") || len(b.IPAM.Config) != 0 || len(b.IPAM.Options) != 0):
		// A chosen subnet could shadow the host's LAN in its routing table.
		return "IPAM: only the default, no subnets"
	}
	for k, v := range b.Options {
		if k != "com.docker.network.bridge.inhibit_ipv4" || v != "true" {
			return "option " + k
		}
	}
	return f.labels(b.Labels)
}

// networkOp is inspect or delete of one of this worker's networks.
func (f *Filter) networkOp(ctx context.Context, m, ref string, q url.Values, body []byte) (*forward, *refusal, error) {
	if len(body) != 0 {
		return nil, deny(m, "a body on a network %s", m), nil
	}
	id, found, owned, err := f.network(ctx, ref)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, missing("network", ref), nil
	}
	if !owned {
		return nil, deny(m, "not a worker network"), nil
	}
	fw := &forward{path: f.prefix + "/networks/" + id}
	if m == http.MethodGet {
		fw.query = pick(q, "verbose", "scope")
	} else {
		fw.after = func([]byte) { f.forget(f.networks, id) }
	}
	return fw, nil, nil
}
