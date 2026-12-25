package agent

import "time"

const DefaultTargetLoad = 0.7

// DefaultJobQueueTimeout is how long a job waits for a worker, while workers
// start or are at full capacity. A negative job_queue_timeout turns waiting off.
const DefaultJobQueueTimeout = 2 * time.Minute

type Config struct {
	EnableUserDataRecording bool          `yaml:"enable_user_data_recording"`
	EnableUserDataRedaction bool          `yaml:"enable_user_data_redaction"`
	TargetLoad              float32       `yaml:"target_load,omitempty"`
	JobQueueTimeout         time.Duration `yaml:"job_queue_timeout,omitempty"`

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
