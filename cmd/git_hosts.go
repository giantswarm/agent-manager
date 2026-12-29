package cmd

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"k8s.io/client-go/kubernetes"

	"github.com/giantswarm/agent-manager/internal/agents"
	"github.com/giantswarm/agent-manager/internal/skills"
)

// gitHosts builds --skills-git-hosts; nil without one.
func (o *serveOptions) gitHosts(kube kubernetes.Interface, log *slog.Logger) (*skills.GitHosts, error) {
	configs, err := skills.ParseGitHosts(o.skillsGitHosts)
	if err != nil || len(configs) == 0 {
		return nil, err
	}
	if o.skillManagerURL == "" {
		return nil, errors.New("needs --skill-manager-url: skill-manager confirms that the caller reads a repository before the installation's credential is attached")
	}
	for i, config := range configs {
		switch name := config.CloneSecretName; {
		case strings.HasPrefix(name, agents.TenantCredentialPrefix):
			return nil, fmt.Errorf("[%d]: the Secret %s carries the prefix %s of a tenant's own credentials, which admission lets a tenant name", i, name, agents.TenantCredentialPrefix)
		case name != "" && (name == o.skillsGitAuth || slices.Contains(splitList(o.skillsGitAuthPrev), name)):
			return nil, fmt.Errorf("[%d]: the Secret %s is the installation's credential for github.com, and a credential is sent to one host only", i, name)
		}
	}
	return skills.NewGitHosts(configs, kube, log)
}
