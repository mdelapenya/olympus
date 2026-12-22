package examples

import (
	_ "embed"
	"encoding/json"
)

//go:embed provider.json
var githubProvider []byte

// GitHubPermissions returns the permissions from the example provider profile.
func GitHubPermissions() (map[string]string, error) {
	var profile struct {
		Permissions map[string]string `json:"permissions"`
	}
	err := json.Unmarshal(githubProvider, &profile)
	return profile.Permissions, err
}
