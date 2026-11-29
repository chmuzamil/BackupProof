// Package protocol defines the agent <-> server wire messages. Agents only
// ever make outbound HTTPS requests; the server never connects to them.
package protocol

import (
	"time"

	"github.com/chmuzamil/backupproof/internal/backend"
	"github.com/chmuzamil/backupproof/internal/proof"
	"github.com/chmuzamil/backupproof/internal/retention"
	"github.com/chmuzamil/backupproof/internal/source"
)

type EnrollRequest struct {
	Token     string `json:"token"`
	Name      string `json:"name"`
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`
	Version   string `json:"version"`
	PublicKey string `json:"publicKey"` // bpkey1:... Ed25519 attestation key
	Docker    bool   `json:"docker"`
}

// SessionRequest starts a short-lived agent session: Signature is the agent's
// Ed25519 signature over server.AgentSessionMessage(agent ID, Time).
type SessionRequest struct {
	Time      int64  `json:"time"`
	Signature []byte `json:"signature"`
}

// SessionResponse is the session token and when it stops working: Expires
// on the dashboard's clock, ExpiresIn in seconds from now, so an agent whose
// clock differs from the dashboard's still renews in time.
type SessionResponse struct {
	Token     string    `json:"token"`
	Expires   time.Time `json:"expires"`
	ExpiresIn int64     `json:"expiresIn"`
}

type EnrollResponse struct {
	AgentID    int64  `json:"agentId"`
	AgentToken string `json:"agentToken"`
	ServerKey  string `json:"serverKey"` // pins the ledger checkpoint key
}

// IdentifyRequest asks a dashboard to prove it holds its key, before an
// agent moves to a new address (backupproof agent set-server).
type IdentifyRequest struct {
	Nonce []byte `json:"nonce"`
}

type IdentifyResponse struct {
	ServerKey string `json:"serverKey"`
	Signature []byte `json:"signature"` // over IdentifyMessage(nonce)
}

// IdentifyMessage is what a dashboard signs to prove who it is.
func IdentifyMessage(nonce []byte) []byte {
	return append([]byte("backupproof-dashboard-identity/v1\n"), nonce...)
}

type PollRequest struct {
	Version string `json:"version"`
	Docker  bool   `json:"docker"`
}

// Lease is a job handed to an agent, including the secrets it needs.
type Lease struct {
	JobID      int64               `json:"jobId"`
	Kind       string              `json:"kind"` // backup | drill | check
	Source     source.Spec         `json:"source"`
	Repository backend.Config      `json:"repository"`
	RepoID     int64               `json:"repositoryId"`
	Password   string              `json:"password"`
	Creds      backend.Credentials `json:"credentials"`
	Retention  retention.Policy    `json:"retention"`
	// Verified lists snapshot IDs with passing drills, protected by retention.
	Verified []string `json:"verified,omitempty"`
	TSAs     []string `json:"tsas,omitempty"`
	// SampleSeed is the current ledger head: an unpredictable, pre-committed
	// seed for read-data sampling so the sample cannot be cherry-picked.
	SampleSeed string `json:"sampleSeed,omitempty"`
	// For drills: the snapshot to restore-test and its content root, taken from
	// the backup attestation the server verified against the source's own
	// agent key. Agents never pick "latest" themselves, so a snapshot planted
	// in a shared repository by another agent is never tested or trusted.
	SnapshotID   string `json:"snapshotId,omitempty"`
	ExpectedRoot string `json:"expectedRoot,omitempty"`
	LeaseSecs    int    `json:"leaseSecs"`
	// Speed limits for this server's storage traffic, bytes per second (0 = none).
	UploadBps   int64 `json:"uploadBps,omitempty"`
	DownloadBps int64 `json:"downloadBps,omitempty"`
	// Transfer tuning (0 = defaults): storage requests at once and bytes of
	// chunk data held in memory.
	Concurrency int   `json:"concurrency,omitempty"`
	MaxInflight int64 `json:"maxInflight,omitempty"`
	// Restore is set for "restore" and "restore-db" jobs.
	Restore *Restore `json:"restore,omitempty"`
	// Copy is the second storage for "copy" jobs (SnapshotID is the backup to copy).
	Copy *CopyTarget `json:"copy,omitempty"`
	// PITR is what point-in-time recovery adds to a job.
	PITR *PITRLease `json:"pitr,omitempty"`
}

// PITRLease is what point-in-time recovery adds to a job.
type PITRLease struct {
	// For "logs" jobs: where the last change-log copy ended (MySQL), old
	// copies to remove, or Stop to remove the item's replication slot instead.
	Start  *source.LogStart `json:"start,omitempty"`
	Forget []string         `json:"forget,omitempty"`
	Stop   bool             `json:"stop,omitempty"`
	// For backups: backups that point-in-time recovery still starts from,
	// which retention must keep.
	Protect []string `json:"protect,omitempty"`
	// For restore tests and database restores: the change-log copies to
	// replay on the backup, oldest first, and the moment to stop at (zero:
	// the end of them).
	Logs   []source.LogRef `json:"logs,omitempty"`
	Target time.Time       `json:"target,omitempty"`
}

type CopyTarget struct {
	Repository backend.Config      `json:"repository"`
	RepoID     int64               `json:"repositoryId"`
	Password   string              `json:"password"`
	Creds      backend.Credentials `json:"credentials"`
}

// Restore says what to restore and where. The backup is SnapshotID, which
// the server checked against this item's signed backup proof.
type Restore struct {
	SnapshotID string   `json:"snapshotId"`
	Paths      []string `json:"paths,omitempty"`  // empty = everything
	Folder     string   `json:"folder,omitempty"` // empty = where it was backed up from
	// Databases: a new database name (or SQLite file path), or replace the original.
	DBTarget  string `json:"dbTarget,omitempty"`
	DBReplace bool   `json:"dbReplace,omitempty"`
	// On another server, where its database is, when that differs from the
	// original: a container, or a host and port.
	DBContainer string `json:"dbContainer,omitempty"`
	DBHost      string `json:"dbHost,omitempty"`
	DBPort      int    `json:"dbPort,omitempty"`
	// Rebuild also puts back a Docker app's project folder and loads its
	// saved images, for setting the app up on a new server.
	Rebuild bool `json:"rebuild,omitempty"`
	// PointInTime puts a database with point-in-time recovery back as it was
	// at this moment (RFC 3339); the dashboard picks the backup (SnapshotID).
	PointInTime string `json:"pointInTime,omitempty"`
}

type LogRequest struct {
	Lines string `json:"lines"`
}

// AttestRequest submits a signed attestation for ledgering. The server
// verifies the signature against the agent's enrolled key before accepting.
type AttestRequest struct {
	Kind       string           `json:"kind"`
	SnapshotID string           `json:"snapshotId"`
	Source     string           `json:"source"`
	Passed     bool             `json:"passed"`
	Envelope   *proof.Envelope  `json:"envelope"`
	Timestamp  *proof.Timestamp `json:"timestamp,omitempty"`
}

type FinishRequest struct {
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
	Result any    `json:"result,omitempty"`
}

// StandbyResponse is what an agent needs to keep backing up on its own while
// the dashboard can't be reached: for each of its items, the backup settings
// (a backup lease without a job) and the times its next backups are due.
type StandbyResponse struct {
	Items []StandbyItem `json:"items"`
}

type StandbyItem struct {
	SourceID int64       `json:"sourceId"`
	Runs     []time.Time `json:"runs"`
	Lease    Lease       `json:"lease"`
}

// OfflineReport is a backup an agent ran while the dashboard was down, sent
// once it's back: the log, the outcome and the signed proofs, which the
// dashboard checks as it checks those of any job.
type OfflineReport struct {
	ID       string          `json:"id"` // random, so a report resent after a lost answer counts once
	SourceID int64           `json:"sourceId"`
	Due      time.Time       `json:"due"`
	Started  time.Time       `json:"started"`
	Finished time.Time       `json:"finished"`
	OK       bool            `json:"ok"`
	Error    string          `json:"error,omitempty"`
	Result   any             `json:"result,omitempty"`
	Log      string          `json:"log"`
	Records  []AttestRequest `json:"records,omitempty"`
}
