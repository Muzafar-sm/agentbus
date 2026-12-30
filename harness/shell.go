package harness

import "os"

// shell is no agent: a turn of it runs its prompt as one shell command line,
// /bin/sh -c <prompt>, in the turn's folder, and makes no model call. It is
// what a command runs (POST /api/v0/turns with command, as the tool run_command
// sends it): a turn where its caller works, whose result is the command's exit
// code and the end of its output (Info.NoModel).
//
// Its flags are /bin/sh's own: -c, --, then the line, so a line that starts
// with a dash is a command, not an option (checked with macOS 13's /bin/sh and
// dash on 2026-11-28).
type shell struct{}

// Shell is the name of the harness a command runs on.
const Shell = "shell"

// ShellProgram is the program a shell turn starts.
const ShellProgram = "/bin/sh"

func (shell) Info() Info {
	return Info{
		Name:    Shell,
		Label:   "Shell",
		Product: "a POSIX shell at " + ShellProgram,
		Program: ShellProgram,
		NoModel: true,
		Access:  []Access{{Kind: None, Label: "No model"}},
	}
}

// The wires are never used: a shell turn reaches no model.
func (shell) Wire(string) (env, args []string)                   { return nil, nil }
func (shell) WireOpenRouter(OpenRouterWire) (env, args []string) { return nil, nil }
func (shell) WireAPI(APIWire) (env, args []string)               { return nil, nil }

// Edit: the command may write its folder, as any process of the runner may.
func (shell) Edit(folders, _ []string) ([]string, string) { return folders, "" }

// OwnInstructions: a command line has no place for instructions.
func (shell) OwnInstructions([]string, string) string {
	return "a shell turn has no place for instructions"
}

func (shell) Native(*os.Root, string) bool { return false }

// Args is -c, -- and the line, as /bin/sh takes a command line.
func (shell) Args(t Turn) []string { return []string{"-c", "--", t.Prompt} }

// ResumeID: a shell turn has no session of its own to continue.
func (shell) ResumeID(_ []byte, current string) string { return current }

// Refuse: nothing. Who may ask for a command is its key's to say.
func (shell) Refuse(Turn) string { return "" }
