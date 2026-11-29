package dockerfilter

// The canonical bodies (RFC HJ D2): exactly the fields the engine's docker
// CLI sends at engine.DockerAPIVersion, captured from a real `docker run`,
// `docker exec` and `docker network create` of the engine's own arguments
// (testdata/*.json holds the captures, and a test decodes each). A field the
// CLI does not send there is unknown here and refused, so a newer client or
// a hand-made request cannot reach a field this filter never checks.
//
// Every field is a pointer, a slice or a map with omitempty, so the rebuilt
// body carries what the client sent and nothing more: an absent field stays
// absent (the daemon's default), a present zero stays present.

// createBody is POST /containers/create.
type createBody struct {
	Hostname         *string           `json:"Hostname,omitempty"`
	Domainname       *string           `json:"Domainname,omitempty"`
	User             *string           `json:"User,omitempty"`
	AttachStdin      *bool             `json:"AttachStdin,omitempty"`
	AttachStdout     *bool             `json:"AttachStdout,omitempty"`
	AttachStderr     *bool             `json:"AttachStderr,omitempty"`
	Tty              *bool             `json:"Tty,omitempty"`
	OpenStdin        *bool             `json:"OpenStdin,omitempty"`
	StdinOnce        *bool             `json:"StdinOnce,omitempty"`
	Env              []string          `json:"Env,omitempty"`
	Cmd              []string          `json:"Cmd,omitempty"`
	Image            *string           `json:"Image,omitempty"`
	Volumes          map[string]empty  `json:"Volumes,omitempty"`
	WorkingDir       *string           `json:"WorkingDir,omitempty"`
	Entrypoint       []string          `json:"Entrypoint,omitempty"`
	Labels           map[string]string `json:"Labels,omitempty"`
	HostConfig       *hostConfig       `json:"HostConfig,omitempty"`
	NetworkingConfig *networkingConfig `json:"NetworkingConfig,omitempty"`
}

// empty is the value of a set-shaped map (Volumes): an object with no field.
type empty struct{}

type hostConfig struct {
	Binds                []string          `json:"Binds,omitempty"`
	ContainerIDFile      *string           `json:"ContainerIDFile,omitempty"`
	LogConfig            *logConfig        `json:"LogConfig,omitempty"`
	NetworkMode          *string           `json:"NetworkMode,omitempty"`
	PortBindings         map[string][]any  `json:"PortBindings,omitempty"`
	RestartPolicy        *restartPolicy    `json:"RestartPolicy,omitempty"`
	AutoRemove           *bool             `json:"AutoRemove,omitempty"`
	VolumeDriver         *string           `json:"VolumeDriver,omitempty"`
	VolumesFrom          []string          `json:"VolumesFrom,omitempty"`
	ConsoleSize          *[2]uint          `json:"ConsoleSize,omitempty"`
	CapAdd               []string          `json:"CapAdd,omitempty"`
	CapDrop              []string          `json:"CapDrop,omitempty"`
	CgroupnsMode         *string           `json:"CgroupnsMode,omitempty"`
	DNS                  []string          `json:"Dns,omitempty"`
	DNSOptions           []string          `json:"DnsOptions,omitempty"`
	DNSSearch            []string          `json:"DnsSearch,omitempty"`
	ExtraHosts           []string          `json:"ExtraHosts,omitempty"`
	GroupAdd             []string          `json:"GroupAdd,omitempty"`
	IpcMode              *string           `json:"IpcMode,omitempty"`
	Cgroup               *string           `json:"Cgroup,omitempty"`
	Links                []string          `json:"Links,omitempty"`
	OomScoreAdj          *int64            `json:"OomScoreAdj,omitempty"`
	PidMode              *string           `json:"PidMode,omitempty"`
	Privileged           *bool             `json:"Privileged,omitempty"`
	PublishAllPorts      *bool             `json:"PublishAllPorts,omitempty"`
	ReadonlyRootfs       *bool             `json:"ReadonlyRootfs,omitempty"`
	SecurityOpt          []string          `json:"SecurityOpt,omitempty"`
	Tmpfs                map[string]string `json:"Tmpfs,omitempty"`
	UTSMode              *string           `json:"UTSMode,omitempty"`
	UsernsMode           *string           `json:"UsernsMode,omitempty"`
	ShmSize              *int64            `json:"ShmSize,omitempty"`
	Sysctls              map[string]string `json:"Sysctls,omitempty"`
	Runtime              *string           `json:"Runtime,omitempty"`
	Isolation            *string           `json:"Isolation,omitempty"`
	CPUShares            *int64            `json:"CpuShares,omitempty"`
	Memory               *int64            `json:"Memory,omitempty"`
	NanoCPUs             *int64            `json:"NanoCpus,omitempty"`
	CgroupParent         *string           `json:"CgroupParent,omitempty"`
	BlkioWeight          *uint16           `json:"BlkioWeight,omitempty"`
	BlkioWeightDevice    []any             `json:"BlkioWeightDevice,omitempty"`
	BlkioDeviceReadBps   []any             `json:"BlkioDeviceReadBps,omitempty"`
	BlkioDeviceWriteBps  []any             `json:"BlkioDeviceWriteBps,omitempty"`
	BlkioDeviceReadIOps  []any             `json:"BlkioDeviceReadIOps,omitempty"`
	BlkioDeviceWriteIOps []any             `json:"BlkioDeviceWriteIOps,omitempty"`
	CPUPeriod            *int64            `json:"CpuPeriod,omitempty"`
	CPUQuota             *int64            `json:"CpuQuota,omitempty"`
	CPURealtimePeriod    *int64            `json:"CpuRealtimePeriod,omitempty"`
	CPURealtimeRuntime   *int64            `json:"CpuRealtimeRuntime,omitempty"`
	CpusetCpus           *string           `json:"CpusetCpus,omitempty"`
	CpusetMems           *string           `json:"CpusetMems,omitempty"`
	Devices              []any             `json:"Devices,omitempty"`
	DeviceCgroupRules    []string          `json:"DeviceCgroupRules,omitempty"`
	DeviceRequests       []any             `json:"DeviceRequests,omitempty"`
	MemoryReservation    *int64            `json:"MemoryReservation,omitempty"`
	MemorySwap           *int64            `json:"MemorySwap,omitempty"`
	MemorySwappiness     *int64            `json:"MemorySwappiness,omitempty"`
	OomKillDisable       *bool             `json:"OomKillDisable,omitempty"`
	PidsLimit            *int64            `json:"PidsLimit,omitempty"`
	Ulimits              []any             `json:"Ulimits,omitempty"`
	CPUCount             *int64            `json:"CpuCount,omitempty"`
	CPUPercent           *int64            `json:"CpuPercent,omitempty"`
	IOMaximumIOps        *uint64           `json:"IOMaximumIOps,omitempty"`
	IOMaximumBandwidth   *uint64           `json:"IOMaximumBandwidth,omitempty"`
	MaskedPaths          *[]string         `json:"MaskedPaths,omitempty"`
	ReadonlyPaths        *[]string         `json:"ReadonlyPaths,omitempty"`
	Init                 *bool             `json:"Init,omitempty"`
}

type logConfig struct {
	Type   *string           `json:"Type,omitempty"`
	Config map[string]string `json:"Config,omitempty"`
}

type restartPolicy struct {
	Name              *string `json:"Name,omitempty"`
	MaximumRetryCount *int64  `json:"MaximumRetryCount,omitempty"`
}

type networkingConfig struct {
	EndpointsConfig map[string]*endpointSettings `json:"EndpointsConfig,omitempty"`
}

// endpointSettings is one network's settings in a create. Only Aliases may
// carry a value (RFC HJ §3.5): a NetworkID could name another network than
// the map key, an address or driver option could do worse.
type endpointSettings struct {
	IPAMConfig          map[string]any    `json:"IPAMConfig,omitempty"`
	Links               []string          `json:"Links,omitempty"`
	Aliases             []string          `json:"Aliases,omitempty"`
	DriverOpts          map[string]string `json:"DriverOpts,omitempty"`
	GwPriority          *int64            `json:"GwPriority,omitempty"`
	NetworkID           *string           `json:"NetworkID,omitempty"`
	EndpointID          *string           `json:"EndpointID,omitempty"`
	Gateway             *string           `json:"Gateway,omitempty"`
	IPAddress           *string           `json:"IPAddress,omitempty"`
	MacAddress          *string           `json:"MacAddress,omitempty"`
	IPPrefixLen         *int64            `json:"IPPrefixLen,omitempty"`
	IPv6Gateway         *string           `json:"IPv6Gateway,omitempty"`
	GlobalIPv6Address   *string           `json:"GlobalIPv6Address,omitempty"`
	GlobalIPv6PrefixLen *int64            `json:"GlobalIPv6PrefixLen,omitempty"`
	DNSNames            []string          `json:"DNSNames,omitempty"`
}

// execBody is POST /containers/{id}/exec.
type execBody struct {
	User         *string  `json:"User,omitempty"`
	Privileged   *bool    `json:"Privileged,omitempty"`
	Tty          *bool    `json:"Tty,omitempty"`
	AttachStdin  *bool    `json:"AttachStdin,omitempty"`
	AttachStderr *bool    `json:"AttachStderr,omitempty"`
	AttachStdout *bool    `json:"AttachStdout,omitempty"`
	DetachKeys   *string  `json:"DetachKeys,omitempty"`
	Env          []string `json:"Env,omitempty"`
	WorkingDir   *string  `json:"WorkingDir,omitempty"`
	Cmd          []string `json:"Cmd,omitempty"`
}

// execStartBody is POST /exec/{id}/start.
type execStartBody struct {
	Detach *bool `json:"Detach,omitempty"`
	Tty    *bool `json:"Tty,omitempty"`
}

// networkBody is POST /networks/create.
type networkBody struct {
	Name       *string           `json:"Name,omitempty"`
	Driver     *string           `json:"Driver,omitempty"`
	Scope      *string           `json:"Scope,omitempty"`
	IPAM       *ipam             `json:"IPAM,omitempty"`
	Internal   *bool             `json:"Internal,omitempty"`
	Attachable *bool             `json:"Attachable,omitempty"`
	Ingress    *bool             `json:"Ingress,omitempty"`
	ConfigOnly *bool             `json:"ConfigOnly,omitempty"`
	ConfigFrom map[string]any    `json:"ConfigFrom,omitempty"`
	Options    map[string]string `json:"Options,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
}

type ipam struct {
	Driver  *string           `json:"Driver,omitempty"`
	Options map[string]string `json:"Options,omitempty"`
	Config  []any             `json:"Config,omitempty"`
}
