package doppler

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-version"
	"github.com/hashicorp/terraform-plugin-go/tfprotov5"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

const (
	accBootstrapToken = "dp.st.synthetic-bootstrap-token"
	accEphemeralToken = "dp.st.synthetic-ephemeral-token-7f3c9a"
	accConsumerSlug   = "synthetic-consumer-user"
)

// newFakeEphemeralAPI serves the Doppler endpoints that the test configuration uses.
// The user lookup succeeds only with the token that the ephemeral resource returns.
func newFakeEphemeralAPI(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var consumerReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _, _ := r.BasicAuth()
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v3/configs/config/secrets/download" &&
			token == accBootstrapToken && q.Get("project") == "backend" && q.Get("config") == "dev":
			_ = json.NewEncoder(w).Encode(map[string]string{"CONSUMER_TOKEN": accEphemeralToken, "REGION": "test-region"})
		case r.Method == http.MethodGet && r.URL.Path == "/v3/workplace/users" &&
			token == accEphemeralToken && q.Get("email") == "consumer@example.test":
			consumerReads.Add(1)
			_ = json.NewEncoder(w).Encode(WorkplaceUsersListResponse{WorkplaceUsers: []WorkplaceUser{{Slug: accConsumerSlug}}})
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"messages":["Invalid auth token"],"success":false}`))
		}
	}))
	t.Cleanup(server.Close)
	return server, &consumerReads
}

// skipBeforeTerraform110 skips the test when the Terraform CLI that the test
// framework will use is older than 1.10, which has no ephemeral resources.
// When no CLI is set or installed, the framework downloads the latest release.
func skipBeforeTerraform110(t *testing.T) {
	t.Helper()
	// The framework uses the same order: an exact path, an exact release, then PATH.
	found := os.Getenv("TF_ACC_TERRAFORM_VERSION")
	if path := os.Getenv("TF_ACC_TERRAFORM_PATH"); path != "" {
		found = terraformCLIVersion(t, path)
	} else if found == "" {
		path, err := exec.LookPath("terraform")
		if err != nil {
			return
		}
		found = terraformCLIVersion(t, path)
	}
	v, err := version.NewVersion(found)
	if err != nil {
		t.Fatalf("parsing the Terraform version %q: %v", found, err)
	}
	if v.LessThan(version.Must(version.NewVersion("1.10.0"))) {
		t.Skipf("ephemeral resources need Terraform 1.10 or later, found %s", found)
	}
}

func terraformCLIVersion(t *testing.T, path string) string {
	t.Helper()
	out, err := exec.Command(path, "version", "-json").Output()
	if err != nil {
		t.Fatalf("reading the Terraform version: %v", err)
	}
	var v struct {
		Version string `json:"terraform_version"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("parsing the Terraform version: %v", err)
	}
	return v.Version
}

// checkSavedFiles reads the state and saved plan files that the Terraform CLI
// wrote under dir. They must hold the consumer data but not the secret value.
func checkSavedFiles(dir, secret, marker string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		var states, plans int
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			var contents [][]byte
			switch entry.Name() {
			case "terraform.tfstate":
				states++
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				contents = append(contents, data)
			case "tfplan":
				plans++
				// A plan file is a zip archive, so read each entry decompressed.
				archive, err := zip.OpenReader(path)
				if err != nil {
					return err
				}
				defer archive.Close()
				for _, file := range archive.File {
					r, err := file.Open()
					if err != nil {
						return err
					}
					data, err := io.ReadAll(r)
					_ = r.Close()
					if err != nil {
						return err
					}
					contents = append(contents, data)
				}
			default:
				return nil
			}
			joined := bytes.Join(contents, nil)
			if bytes.Contains(joined, []byte(secret)) {
				return fmt.Errorf("%s holds the ephemeral secret value", path)
			}
			if !bytes.Contains(joined, []byte(marker)) {
				return fmt.Errorf("%s does not hold the consumer data, so the check cannot be trusted", path)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if states == 0 || plans == 0 {
			return fmt.Errorf("found %d state files and %d saved plans, want at least one of each", states, plans)
		}
		return nil
	}
}

// TestAccEphemeralSecrets_providerToken runs the Terraform CLI against a local fake
// of the Doppler API, so it needs Terraform 1.10 or later but no Doppler token.
// A second provider uses a secret from the ephemeral resource as its token.
func TestAccEphemeralSecrets_providerToken(t *testing.T) {
	server, consumerReads := newFakeEphemeralAPI(t)
	for _, env := range []string{"DOPPLER_OIDC_IDENTITY", "DOPPLER_OIDC_TOKEN", "DOPPLER_OIDC_TOKEN_FILE"} {
		t.Setenv(env, "")
	}
	// The framework creates its working directories here, so the check can read the saved files.
	workDir := t.TempDir()
	t.Setenv("TF_ACC_TEMP_DIR", workDir)

	config := fmt.Sprintf(`
provider "doppler" {
  host          = %[1]q
  doppler_token = %[2]q
}

ephemeral "doppler_secrets" "source" {
  project = "backend"
  config  = "dev"
}

provider "doppler" {
  alias         = "consumer"
  host          = %[1]q
  doppler_token = ephemeral.doppler_secrets.source.map.CONSUMER_TOKEN
}

data "doppler_user" "consumer" {
  provider = doppler.consumer
  email    = "consumer@example.test"
}
`, server.URL, accBootstrapToken)

	resource.Test(t, resource.TestCase{
		PreCheck: func() { skipBeforeTerraform110(t) },
		ProtoV5ProviderFactories: map[string]func() (tfprotov5.ProviderServer, error){
			"doppler": func() (tfprotov5.ProviderServer, error) { return NewProviderServer(), nil },
		},
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("data.doppler_user.consumer", "slug", accConsumerSlug),
					func(*terraform.State) error {
						if consumerReads.Load() == 0 {
							return fmt.Errorf("the consumer provider did not read from Doppler with the ephemeral token")
						}
						return nil
					},
					checkSavedFiles(workDir, accEphemeralToken, accConsumerSlug),
				),
			},
		},
	})
}
