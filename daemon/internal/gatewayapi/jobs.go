package gatewayapi

// Job operations, as named in the app capability's "ops" lists. They let one
// other machine, named in this host's settings, ask for its approved jobs and
// report on them. The gateway passes both to a fixed command and never reads
// what is in them. Both are off until the settings name a machine. See "Jobs
// for another machine" in docs/gateway.md.
const (
	// OpJobNext asks for the caller's next approved job. Asking doesn't use
	// the job up.
	OpJobNext = "job-next"
	// OpJobReport reports the state and output of a job.
	OpJobReport = "job-report"
)

// IsJobOp reports whether op is one of the job operations.
func IsJobOp(op string) bool { return op == OpJobNext || op == OpJobReport }

// JobContract is the version of what JobCommandRequest and JobCommandResponse
// mean.
const JobContract = 1

// JobMachine is the caller as the gateway checked it, never as it says it is.
type JobMachine struct {
	Name   string `json:"name"`
	NodeID string `json:"node_id"`
}
