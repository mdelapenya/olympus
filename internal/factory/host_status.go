package factory

import (
	"context"
	"encoding/json"
	"os"

	"github.com/mdelapenya/olympus/observatory"
)

type HostCapabilities struct {
	Enrolled    bool   `json:"enrolled"`
	Observation string `json:"observation"`
	Health      string `json:"health"`
	Execution   string `json:"execution"`
}

type hostObservation struct {
	authorized map[string]string
	conflict   bool
	sample     bool
}

// Use the same join as serve, once per snapshot. No tracked path by itself
// authorizes even a filesystem check.
func resolveHosts(inventory Metadata, mapping string, sample bool) (hostObservation, error) {
	var hosts hostObservation
	if mapping == "" {
		return hosts, nil
	}
	private, err := readPrivateMapping(mapping)
	if err != nil {
		return hosts, err
	}
	raw, err := json.Marshal(inventory)
	if err != nil {
		return hosts, err
	}
	agents, err := observatory.JoinTeamInventory(raw, private)
	if err != nil {
		return hostObservation{conflict: true}, nil
	}
	hosts.authorized = make(map[string]string)
	hosts.sample = sample
	for _, a := range agents {
		if !a.Unavailable && a.Host != "" {
			hosts.authorized[a.Name] = a.Host
		}
	}
	return hosts, nil
}

func (h hostObservation) inspect(ctx context.Context, r *AgentInspection) {
	c := &HostCapabilities{Enrolled: true, Observation: "unauthorized", Health: "not_sampled", Execution: "unsupported"}
	r.Capabilities = c
	root := h.authorized[r.Name]
	switch {
	case h.conflict:
		c.Observation = "conflict"
		r.Diagnostics = []string{"Check the private mapping and team inventory for invalid or conflicting targets."}
		return
	case root == "" || root != r.Record.Host:
		r.Diagnostics = []string{"Supply --mapping FILE with an owner-only JSON mapping from this name to its exact host path."}
		return
	}
	c.Observation = "authorized"
	canonical, err := canonicalPath(root)
	if err != nil && os.IsNotExist(err) {
		c.Health = "missing"
		r.Diagnostics = []string{"The authorized host checkout is missing."}
		return
	}
	if err != nil || canonical != root {
		c.Health = "unavailable"
		r.Diagnostics = []string{"The authorized path is inaccessible or redirected. Check the original checkout."}
		return
	}
	if !h.sample {
		r.Diagnostics = []string{"Observation authorized. Add --sample to check the checkout now."}
		return
	}
	if err := (observatory.Probe{}).SampleCheckout(ctx, root); err != nil {
		c.Health = "probe_failed"
		r.Diagnostics = []string{"Could not sample the authorized Git checkout."}
		return
	}
	c.Health = "healthy"
}

func (r *AgentInspection) invalidate(err error) {
	r.Status = "unavailable"
	r.Verified = false
	r.Capabilities = nil
	r.Diagnostics = append(r.Diagnostics, err.Error())
}
