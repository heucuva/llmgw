package workflow

type Options struct {
	Directory, Profile, Team          string
	ProjectWorkflows, ProjectBackends bool
	OnMissingProject                  func(string) `json:"-"`
}
