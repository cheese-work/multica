package main

// github_token_source_env_compose_test.go — MULTICA_GITHUB_TOKEN_SOURCE is the
// server kill switch for daemon keyless GitHub token minting (CHE-10669),
// alongside GITHUB_APP_ID and GITHUB_APP_PRIVATE_KEY. Compose forwards only
// variables named in `environment:`, so omitting it leaves C00's .env setting
// unreachable inside the container (CHE-11393 / CHE-11444). The A/B overlay
// (deploy/cd/docker-compose.ab.yml) extends this backend service.

import "testing"

func TestGitHubTokenSourceEnvIsPassedIntoTheBackendContainer(t *testing.T) {
	t.Parallel()

	compose := readRepoFile(t, "docker-compose.selfhost.yml")
	for _, name := range []string{
		"GITHUB_APP_ID",
		"GITHUB_APP_PRIVATE_KEY",
		"MULTICA_GITHUB_TOKEN_SOURCE",
	} {
		if !hasLinePrefix(compose, name+": ${"+name+":-}") {
			t.Fatalf("docker-compose.selfhost.yml backend environment: must contain `%s: ${%s:-}`.", name, name)
		}
	}
}
