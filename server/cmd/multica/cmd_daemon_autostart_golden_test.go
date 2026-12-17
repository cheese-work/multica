package main

import (
	"strconv"
	"strings"
	"testing"
)

// Golden proof for CHE-11841 slice 8.3: registering boot autostart is
// unchanged by the supervisor and handover work. The unit stays Type=simple
// with the default control-group semantics, so systemd's MainPID is the
// process `daemon start --foreground` runs and a worker reload never touches
// it; neither file mentions the supervisor.

const goldenSystemdUnit = `# multica-managed-autostart
[Unit]
Description=Multica agent runtime daemon
StartLimitIntervalSec=120
StartLimitBurst=5

[Service]
Type=simple
ExecStart=/usr/local/bin/multica daemon start --foreground --profile staging
Environment="PATH=/home/u/.local/bin:/usr/bin"
Restart=on-failure
RestartSec=10
RestartForceExitStatus=@STATUS@

[Install]
WantedBy=default.target
`

const goldenLaunchAgentPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>@MARKER_KEY@</key>
	<string>@MARKER_VALUE@</string>
	<key>Label</key>
	<string>ai.multica.daemon.staging</string>
	<key>ProgramArguments</key>
	<array>
		<string>/opt/homebrew/bin/multica</string>
		<string>daemon</string>
		<string>start</string>
		<string>--foreground</string>
		<string>--profile</string>
		<string>staging</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
	<key>PATH</key>
	<string>/usr/bin:/opt/homebrew/bin</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>ProcessType</key>
	<string>Background</string>
</dict>
</plist>
`

func TestSystemdUnitGolden(t *testing.T) {
	t.Parallel()
	got := systemdUnitContent(autostartSpec{
		Exe:     "/usr/local/bin/multica",
		Args:    autostartArgs("staging"),
		PathEnv: "/home/u/.local/bin:/usr/bin",
	})
	want := strings.NewReplacer("# multica-managed-autostart", autostartManagedComment, "@STATUS@", strconv.Itoa(daemonSystemdHandoffExitStatus)).Replace(goldenSystemdUnit)
	if got != want {
		t.Fatalf("systemd unit changed.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	for _, banned := range []string{"supervisor", "KillMode", "Type=forking", "Type=notify", "Type=exec", "--supervisor"} {
		if strings.Contains(got, banned) {
			t.Errorf("unit must not contain %q: it would change which process systemd tracks", banned)
		}
	}
}

func TestLaunchAgentPlistGolden(t *testing.T) {
	t.Parallel()
	got := launchAgentPlistContent(autostartSpec{
		Exe:     "/opt/homebrew/bin/multica",
		Args:    autostartArgs("staging"),
		PathEnv: "/usr/bin:/opt/homebrew/bin",
	}, launchAgentLabel("staging"))
	want := strings.NewReplacer("@MARKER_KEY@", autostartPlistMarkerKey, "@MARKER_VALUE@", autostartPlistMarkerValue).Replace(goldenLaunchAgentPlist)
	if got != want {
		t.Fatalf("launch agent plist changed.\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if strings.Contains(got, "supervisor") {
		t.Error("plist must not mention the supervisor")
	}
}

// Boot autostart never registers the opt-in supervisor path.
func TestAutostartArgsNeverCarrySupervisorFlag(t *testing.T) {
	t.Parallel()
	for _, profile := range []string{"", "staging"} {
		if strings.Contains(strings.Join(autostartArgs(profile), " "), "supervisor") {
			t.Errorf("autostartArgs(%q) enables the supervisor", profile)
		}
	}
}
