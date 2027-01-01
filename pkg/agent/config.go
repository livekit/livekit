package agent

import (
	"fmt"
	"time"
)

const DefaultTargetLoad = 0.7

// WorkerSelection is how a node picks one of its available workers for a job.
type WorkerSelection string

const (
	// WorkerSelectionWeightedRandom picks at random, weighted by the capacity
	// each worker has left (1 - load). This is the default.
	WorkerSelectionWeightedRandom WorkerSelection = "weighted_random"
	// WorkerSelectionRoundRobin takes the workers in turn, whatever their load.
	WorkerSelectionRoundRobin WorkerSelection = "round_robin"
	// WorkerSelectionWeightedRoundRobin takes the workers in turn, giving each a
	// share of the turns proportional to the capacity it has left (1 - load).
	WorkerSelectionWeightedRoundRobin WorkerSelection = "weighted_round_robin"
	// WorkerSelectionLeastConnections picks the worker running the fewest jobs.
	WorkerSelectionLeastConnections WorkerSelection = "least_connections"
)

// Validate reports whether s is a known strategy. Empty means the default.
func (s WorkerSelection) Validate() error {
	switch s {
	case "",
		WorkerSelectionWeightedRandom,
		WorkerSelectionRoundRobin,
		WorkerSelectionWeightedRoundRobin,
		WorkerSelectionLeastConnections:
		return nil
	default:
		return fmt.Errorf("unknown agents.worker_selection %q", string(s))
	}
}

type Config struct {
	EnableUserDataRecording bool    `yaml:"enable_user_data_recording"`
	EnableUserDataRedaction bool    `yaml:"enable_user_data_redaction"`
	TargetLoad              float32 `yaml:"target_load,omitempty"`

	// WorkerSelection is how a node picks one of its available workers for a
	// job; empty takes WorkerSelectionWeightedRandom
	WorkerSelection WorkerSelection `yaml:"worker_selection,omitempty"`

	// agent HTTP endpoints data plane; zero values take the endpoint package
	// defaults
	Endpoints EndpointsConfig `yaml:"endpoints,omitempty"`
}

type EndpointsConfig struct {
	// Disabled turns off the /agents/{agent_name}/{deployment}/... front and
	// rejects registrations that declare endpoints.
	Disabled bool `yaml:"disabled,omitempty"`

	// MaxStreams caps concurrent endpoint streams per worker session (at most
	// limits.MaxWorkerSessionStreams); 0 takes the endpoint package default.
	MaxStreams uint32 `yaml:"max_streams,omitempty"`

	// MaxTunnels caps one worker's concurrent WebSocket tunnels, reserving the
	// rest of its streams for HTTP routes; 0 takes half of MaxStreams.
	MaxTunnels uint32 `yaml:"max_tunnels,omitempty"`

	// TunnelDrainTimeout is how long a WebSocket tunnel outlives its worker or
	// this node starting to drain; 0 takes the endpoint package default.
	TunnelDrainTimeout time.Duration `yaml:"tunnel_drain_timeout,omitempty"`
}
