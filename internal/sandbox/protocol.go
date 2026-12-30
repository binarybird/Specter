package sandbox

// The first process in a sandbox is Specter's own. It opens every connection
// to the host, over one socket. The first byte says what a connection is for.
const (
	forControl = 'c' // lines of JSON: a report, the setup, then orders and answers. Its end is the end of the sandbox
	forStdio   = 'i'
	forErrors  = 'e'
	forFiles   = 'f' // a tar archive, after an order to collect
	forProxy   = 'p'
)

const (
	insideDir  = "/.specter"
	socketPath = insideDir + "/io/s"
	proxyPort  = "127.0.0.1:3128"

	// InitArg is the argument that makes specterd act as the first process.
	InitArg = "sandbox-init"
)

// report is what the first process finds before anything else runs.
type report struct {
	UID          int      `json:"uid"`
	UIDMap       string   `json:"uidMap"`
	Capabilities []string `json:"capabilities"` // that are not empty
	NoNewPrivs   bool     `json:"noNewPrivs"`
	Seccomp      bool     `json:"seccomp"`
	ReadOnlyRoot bool     `json:"readOnlyRoot"`
	Interfaces   []string `json:"interfaces"` // that are up, without loopback
	CPU          string   `json:"cpu"`
	Memory       string   `json:"memory"`
	Swap         string   `json:"swap"`
	Pids         string   `json:"pids"`
	Problem      string   `json:"problem,omitempty"`
}

type setup struct {
	Command   []string          `json:"command"`
	Env       map[string]string `json:"env"`
	Files     map[string][]byte `json:"files"`
	Artifacts string            `json:"artifacts"`
	Writable  []string          `json:"writable"`
}

type order struct {
	Collect bool `json:"collect,omitempty"`
	Events  bool `json:"events,omitempty"`
}

type answer struct {
	OutOfMemory bool   `json:"outOfMemory,omitempty"`
	DiskFull    bool   `json:"diskFull,omitempty"`
	Exited      bool   `json:"exited,omitempty"`
	Problem     string `json:"problem,omitempty"`
}
