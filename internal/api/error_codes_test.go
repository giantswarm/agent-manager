package api

import (
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/giantswarm/mcp-toolkit/problem"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	contract "github.com/giantswarm/agent-manager/api"
)

func TestValidateRequestSchema(t *testing.T) {
	var document map[string]any
	require.NoError(t, yaml.Unmarshal(contract.OpenAPI, &document))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("openapi.json", document))
	request, err := compiler.Compile("openapi.json#/paths/~1api~1v1~1agents~1validate/post/requestBody/content/application~1json/schema")
	require.NoError(t, err)
	require.NoError(t, request.Validate(map[string]any{"name": "sre"}))
	require.NoError(t, request.Validate(map[string]any{"name": "sre", "update": true, "default": "", "tags": []any{}}))
	require.Error(t, request.Validate(map[string]any{"update": true}))
	require.Error(t, request.Validate(map[string]any{"name": "sre", "update": true, "default": "unknown"}))
}

type contractOperation struct {
	OperationID string                    `json:"operationId"`
	Responses   map[string]map[string]any `json:"responses"`
}

type contractDocument struct {
	Paths map[string]struct {
		Get    *contractOperation `json:"get"`
		Post   *contractOperation `json:"post"`
		Patch  *contractOperation `json:"patch"`
		Delete *contractOperation `json:"delete"`
	} `json:"paths"`
	Components struct {
		Schemas struct {
			Error struct {
				Properties struct {
					Code struct {
						Enum []string `json:"enum"`
					} `json:"code"`
				} `json:"properties"`
			} `json:"Error"`
		} `json:"schemas"`
	} `json:"components"`
}

func readContract(t *testing.T) contractDocument {
	t.Helper()
	var document contractDocument
	require.NoError(t, yaml.Unmarshal(contract.OpenAPI, &document))
	return document
}

// TestTheContractDescribesTheRoutes compares both directions: a client
// generated from the contract calls no path the server does not serve, and
// misses none it does. The probes are outside the API.
func TestTheContractDescribesTheRoutes(t *testing.T) {
	var described []string
	for path, item := range readContract(t).Paths {
		if !strings.HasPrefix(path, Prefix+"/") {
			continue
		}
		for method, operation := range map[string]*contractOperation{
			http.MethodGet: item.Get, http.MethodPost: item.Post, http.MethodPatch: item.Patch, http.MethodDelete: item.Delete,
		} {
			if operation != nil {
				described = append(described, method+" "+path)
			}
		}
	}
	var served []string
	for _, r := range (&REST{}).routes() {
		served = append(served, r.method+" "+Prefix+r.path)
	}
	assert.ElementsMatch(t, served, described)
}

// Every operation that acts on a backend as the caller can answer a refused
// request, token or permission, and a failed backend.
func TestEveryOperationOnABackendListsItsErrorStatuses(t *testing.T) {
	static := []string{"healthz", "readyz", "getInfo", "getOpenAPI"}
	for operation, statuses := range contractErrorStatuses(t, readContract(t)) {
		if slices.Contains(static, operation) {
			continue
		}
		assert.Subset(t, statuses, []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusBadGateway}, operation)
	}
}

// contractErrorStatuses is every operation's listed 4xx and 5xx statuses by
// operationId.
func contractErrorStatuses(t *testing.T, document contractDocument) map[string][]int {
	t.Helper()
	out := map[string][]int{}
	for _, item := range document.Paths {
		for _, operation := range []*contractOperation{item.Get, item.Post, item.Patch, item.Delete} {
			if operation == nil {
				continue
			}
			require.NotEmpty(t, operation.OperationID)
			statuses := []int{}
			for key := range operation.Responses {
				status, err := strconv.Atoi(key)
				require.NoError(t, err, "%s lists response %q", operation.OperationID, key)
				if status >= http.StatusBadRequest {
					statuses = append(statuses, status)
				}
			}
			out[operation.OperationID] = statuses
		}
	}
	return out
}

// Every code the server answers is one the contract's Error.code lists, and
// the contract lists no other, so a client generated from it can switch on
// each.
func TestTheContractListsEveryErrorCode(t *testing.T) {
	listed := readContract(t).Components.Schemas.Error.Properties.Code.Enum
	require.NotEmpty(t, listed)

	answered := []string{problem.BackendError.Code, problem.GrantRequired.Code}
	for _, c := range errorTypes {
		answered = append(answered, c.problem.Code)
	}
	assert.ElementsMatch(t, answered, listed)
}

// docs/errors.md has a section for each problem type of agent-manager's own.
func TestOwnProblemTypesAreDocumented(t *testing.T) {
	page, err := os.ReadFile("../../docs/errors.md")
	require.NoError(t, err)
	for _, c := range errorTypes {
		if strings.HasPrefix(c.problem.URI, errorDocs) {
			assert.Equal(t, errorDocs+c.problem.Code, c.problem.URI)
			assert.Contains(t, string(page), "\n## "+c.problem.Code+"\n\n"+strconv.Itoa(c.problem.Status)+". ")
		}
	}
}

// No operation lists an error status that no route of the server answers.
// The check is global, not per route: an operation that lists a status only
// another route answers still passes.
func TestNoOperationListsAnErrorStatusNoRouteAnswers(t *testing.T) {
	answered := []int{problem.BackendError.Status, problem.GrantRequired.Status}
	for _, c := range errorTypes {
		answered = append(answered, c.problem.Status)
	}
	for operation, statuses := range contractErrorStatuses(t, readContract(t)) {
		for _, status := range statuses {
			assert.Contains(t, answered, status, "%s lists %d", operation, status)
		}
	}
}
