package organizations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/giantswarm/gitops-commit/provenance"
	orgv1alpha1 "github.com/giantswarm/organization-operator/api/v1alpha1"
)

const hash = "0123456789abcdef0123456789abcdef01234567"

func TestCommitURL(t *testing.T) {
	repository := provenance.Repository{Owner: "giantswarm", Name: "gazelle-configs"}
	for _, tc := range []struct {
		name, revision, want string
	}{
		{"branch", "main@sha1:" + hash, "https://github.com/giantswarm/gazelle-configs/commit/" + hash},
		{"without a branch", "sha1:" + hash, "https://github.com/giantswarm/gazelle-configs/commit/" + hash},
		{"tag holding @", "v1@rc@sha1:" + hash, "https://github.com/giantswarm/gazelle-configs/commit/" + hash},
		{"empty", "", ""},
		{"OCI digest", "latest@sha256:" + hash + hash[:24], ""},
		{"short hash", "main@sha1:" + hash[:12], ""},
		{"not hex", "main@sha1:" + hash[:39] + "/", ""},
		{"upper case", "main@sha1:" + "0123456789ABCDEF0123456789ABCDEF01234567", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, commitURL(repository, tc.revision))
		})
	}
}

func TestSummaryLastAppliedRevision(t *testing.T) {
	org := &orgv1alpha1.Organization{
		ObjectMeta: metav1.ObjectMeta{Name: "treasury"},
		Spec:       orgv1alpha1.OrganizationSpec{Capabilities: orgv1alpha1.OrganizationCapabilities{AgentPlatform: &orgv1alpha1.AgentPlatformSpec{Enabled: true}}},
		Status:     orgv1alpha1.OrganizationStatus{Capabilities: orgv1alpha1.OrganizationCapabilitiesStatus{AgentPlatform: &orgv1alpha1.AgentPlatformStatus{LastAppliedRevision: "main@sha1:" + hash}}},
	}

	got := (&Service{}).summary(org, fluxState{})
	assert.Equal(t, "main@sha1:"+hash, got.LastAppliedRevision)
	assert.Empty(t, got.LastAppliedRevisionURL, "without mode commit the repository is unknown")

	assert.Empty(t, got.LastAppliedFile)
	assert.Empty(t, got.LastAppliedFileURL)

	commit := &CommitConfig{Objects: provenance.Location{Repository: provenance.Repository{Owner: "giantswarm", Name: "gazelle-configs"}, Branch: "main", Directory: "management-clusters/gazelle/organizations"}}
	got = (&Service{cfg: Config{Commit: commit}}).summary(org, fluxState{})
	assert.Equal(t, "https://github.com/giantswarm/gazelle-configs/commit/"+hash, got.LastAppliedRevisionURL)
	assert.Equal(t, "management-clusters/gazelle/organizations/treasury.yaml", got.LastAppliedFile)
	assert.Equal(t, "https://github.com/giantswarm/gazelle-configs/blob/"+hash+"/"+got.LastAppliedFile, got.LastAppliedFileURL)

	org.Status.Capabilities.AgentPlatform.LastAppliedRevision = "latest@sha256:" + hash + hash[:24]
	got = (&Service{cfg: Config{Commit: commit}}).summary(org, fluxState{})
	assert.Empty(t, got.LastAppliedFile, "without a commit there is no file to point at")
	assert.Empty(t, got.LastAppliedFileURL)
}

func TestFileURL(t *testing.T) {
	repository := provenance.Repository{Owner: "giantswarm", Name: "gazelle-configs"}
	assert.Equal(t, "https://github.com/giantswarm/gazelle-configs/blob/"+hash+"/orgs/treasury.yaml",
		fileURL(repository, "main@sha1:"+hash, "orgs/treasury.yaml"))
	assert.Empty(t, fileURL(repository, "main@sha1:"+hash[:12], "orgs/treasury.yaml"))
}
