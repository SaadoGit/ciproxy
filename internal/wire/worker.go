package wire

import "github.com/SaadoGit/ciproxy/internal/manifest"

// Worker ↔ hub DTOs (§5.2).

// SyncRequest is the body of POST /v1/worker/sync. Session 0 is a hello.
type SyncRequest struct {
	Session int64         `json:"session"`
	BootID  string        `json:"boot_id"` // time-sortable (NewID): a newer boot has a greater ID
	Version string        `json:"version"`
	Caps    WorkerCaps    `json:"caps"`
	Load    WorkerLoad    `json:"load"`
	Leases  []LeaseReport `json:"leases"`
}

// WorkerCaps is what the worker can run. Trust and priority are never
// self-reported: they come from hub config (§2.2).
type WorkerCaps struct {
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Docker     bool   `json:"docker"`
	DockerOnly bool   `json:"docker_only,omitempty"` // R6-7: only accept jobs with container != nil
	// ContainerPlatform is the "os/arch" of the worker's Docker daemon when it
	// differs from OS/Arch (a Linux engine on a Windows or macOS host): the
	// worker also runs container jobs that require that platform (R6-9).
	ContainerPlatform string   `json:"container_platform,omitempty"`
	Tags              []string `json:"tags"`
	Slots             int      `json:"slots"`
}

// WorkerLoad is the worker's current load; Accepting is computed on the
// worker with hysteresis, slot counting is hub-side.
type WorkerLoad struct {
	CPU        float64 `json:"cpu"`
	MemFreeMB  int64   `json:"mem_free_mb"`
	DiskFreeMB int64   `json:"disk_free_mb"`
	Accepting  bool    `json:"accepting"`
	Reason     string  `json:"reason,omitempty"` // R6-6/R6-7: e.g. "disk low" when Accepting is false
}

// LeaseState is what a worker reports about a lease it holds.
type LeaseState string

const (
	LeaseStarting LeaseState = "starting" // received; fetching source, preparing the workspace
	LeaseRunning  LeaseState = "running"  // the job's process tree has started
)

// LeaseReport lists one lease the worker holds; listing it acknowledges and
// renews it.
type LeaseReport struct {
	ID           string     `json:"id"` // lease_id = attempt_id
	State        LeaseState `json:"state"`
	RawLogOffset int64      `json:"raw_log_offset"`
}

// SyncResponse answers a sync. It is always recomputed from SQLite, so a lost
// reply needs no recovery.
type SyncResponse struct {
	Session   int64        `json:"session"`
	LeaseTTLS int          `json:"lease_ttl_s"` // LeaseTTL in seconds: the worker's self-fence window
	Assign    []Assignment `json:"assign"`      // repeated until a sync lists the lease
	Cancel    []string     `json:"cancel"`      // live leases with a cancel requested
	Unknown   []string     `json:"unknown"`     // reported lease IDs the hub does not hold: kill them
}

// Assignment is one lease handed to the worker.
type Assignment struct {
	LeaseID string       `json:"lease_id"`
	Project string       `json:"project"`
	Commit  string       `json:"commit"`
	Job     manifest.Job `json:"job"` // the effective job; Job.Name is its name
	// Platform is the "os/arch" the router chose. When it is not the worker's
	// own, the job must run in a container on the Docker daemon (R6-9).
	Platform string            `json:"platform,omitempty"`
	Secrets  map[string]string `json:"secrets"` // only the job's declared secrets; never persisted
	TimeoutS int64             `json:"timeout_s"`
}

// LogAck answers POST /v1/leases/{id}/logs?offset=N with the acknowledged raw
// offset. A wrong offset is a 409 ErrorBody with code wrong_offset carrying
// the same number.
type LogAck struct {
	RawOffset int64 `json:"raw_offset"`
}
