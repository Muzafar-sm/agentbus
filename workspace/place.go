package workspace

import "github.com/staysup/agentbus/ids"

// Place is one folder a job names: its reference, and its name where a workspace
// made before 0.7.7 had several.
type Place struct {
	Name ids.FolderName `json:"name,omitempty"`
	Ref  string         `json:"folder_ref"`
}
