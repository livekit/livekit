package agent

import "time"

const DefaultTargetLoad = 0.7

// DefaultJobQueueTimeout is the maximum time a job request will wait for
// an available worker before returning ResourceExhausted. This covers the
// window where workers are scaling up (e.g. Kubernetes HPA/KEDA) or
// temporarily at full capacity.
const DefaultJobQueueTimeout = 2 * time.Minute

type Config struct {
	EnableUserDataRecording bool    `yaml:"enable_user_data_recording"`
	EnableUserDataRedaction bool    `yaml:"enable_user_data_redaction"`
	TargetLoad              float32 `yaml:"target_load,omitempty"`
	// JobQueueTimeout limits how long a job waits for a worker. 0 uses
	// DefaultJobQueueTimeout. If negative, jobs do not wait: a job that no worker
	// can take at once fails.
	JobQueueTimeout time.Duration `yaml:"job_queue_timeout,omitempty"`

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
