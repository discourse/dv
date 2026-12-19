package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"dv/internal/config"
	"dv/internal/docker"
	"dv/internal/session"
	"dv/internal/xdg"
)

var newCmd = &cobra.Command{
	Use:   "new [NAME]",
	Short: "Create a new agent for the selected image and select it",
	Args:  cobra.RangeArgs(0, 1),
	RunE: func(cmd *cobra.Command, args []string) (err error) {
		configDir, err := xdg.ConfigDir()
		if err != nil {
			return err
		}
		cfg, err := config.LoadOrCreate(configDir)
		if err != nil {
			return err
		}

		templatePath, _ := cmd.Flags().GetString("template")

		// Fall back to config default if flag not provided
		if templatePath == "" && cfg.DefaultTemplate != "" {
			templatePath = cfg.DefaultTemplate
		}

		var tpl *templateConfig
		if templatePath != "" {
			var data []byte
			if strings.HasPrefix(templatePath, "http://") || strings.HasPrefix(templatePath, "https://") {
				resp, fetchErr := http.Get(templatePath)
				if fetchErr != nil {
					return fmt.Errorf("fetch template URL: %w", fetchErr)
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					return fmt.Errorf("fetch template URL: %s returned status %d", templatePath, resp.StatusCode)
				}
				data, err = io.ReadAll(resp.Body)
				if err != nil {
					return fmt.Errorf("read template body: %w", err)
				}
			} else {
				data, err = os.ReadFile(templatePath)
				if err != nil {
					return fmt.Errorf("read template: %w", err)
				}
			}
			tpl, err = parseTemplateConfig(bytes.NewReader(data))
			if err != nil {
				return fmt.Errorf("template %q: %w", templatePath, err)
			}
		}

		sshRequiredByArgs := false
		pluginInputs, _ := cmd.Flags().GetStringArray("plugin")
		pluginFlags, err := resolvePluginSpecs(pluginInputs)
		if err != nil {
			return err
		}
		if len(pluginFlags) > 0 {
			if tpl == nil {
				tpl = &templateConfig{}
			}
			tpl.Plugins = append(tpl.Plugins, pluginFlags...)
			for _, input := range pluginInputs {
				if pluginSpecNeedsSSH(input) {
					sshRequiredByArgs = true
					break
				}
			}
		}

		themeInputs, _ := cmd.Flags().GetStringArray("theme")
		themeFlags, err := resolveThemeSpecs(themeInputs)
		if err != nil {
			return err
		}
		if len(themeFlags) > 0 {
			if tpl == nil {
				tpl = &templateConfig{}
			}
			tpl.Themes = append(tpl.Themes, themeFlags...)
			for _, input := range themeInputs {
				if gitSpecNeedsSSH(input) {
					sshRequiredByArgs = true
					break
				}
			}
		}

		sshRequired := sshRequiredByArgs || templateNeedsSSH(tpl)
		setting := sshForwardSetting{}
		if tpl != nil {
			setting = tpl.Git.SSHForward
		}

		sshForwardFlag, _ := cmd.Flags().GetString("ssh-forward")
		sshForwardMode, err := resolveSSHForwardMode(sshForwardFlag, setting, sshRequired)
		if err != nil {
			return err
		}

		prFlagStr, _ := cmd.Flags().GetString("pr")
		branchFlag, _ := cmd.Flags().GetString("branch")
		var prFlag int
		if prFlagStr != "" {
			var prErr error
			prFlag, prErr = ResolvePR(cmd, cfg, prFlagStr)
			if prErr != nil {
				return prErr
			}
		}

		imageOverride, _ := cmd.Flags().GetString("image")
		localPluginInputs, _ := cmd.Flags().GetStringArray("plugin-local")
		if autoStopIdle, _ := cmd.Flags().GetString("auto-stop-idle"); strings.TrimSpace(autoStopIdle) != "" {
			if _, err := parseAge(autoStopIdle); err != nil {
				return err
			}
		}

		name := ""
		explicitName := len(args) == 1
		if len(args) == 1 {
			name = args[0]
		} else if prFlag > 0 {
			targetBranch, err := prHeadBranchName(cfg, prFlag)
			if err != nil {
				return err
			}
			name = uniqueAgentName(agentNameSlug(targetBranch))
		} else if len(localPluginInputs) > 0 {
			// Name the agent after the local plugin instead of a generic autogen name.
			pname, err := localPluginName(localPluginInputs[0])
			if err != nil {
				return err
			}
			name = uniqueAgentName(agentNameSlug(pname))
		}
		if name == "" {
			name = autogenName()
		}
		if err := checkPrimaryHostname(cfg, name); err != nil {
			return err
		}
		if explicitName {
			proceed, err := confirmInvalidRailsHostname(cmd, name)
			if err != nil {
				return err
			}
			if !proceed {
				fmt.Fprintln(cmd.OutOrStdout(), "Aborted.")
				return nil
			}
		}
		if docker.Exists(name) {
			return fmt.Errorf("an agent named '%s' already exists", name)
		}

		// Cleanup on failure
		keepOnFailure, _ := cmd.Flags().GetBool("keep-on-failure")
		verbose, _ := cmd.Flags().GetBool("verbose")
		containerCreated := false
		provisioningComplete := false
		previousSessionAgent := session.GetCurrentAgent()
		sessionSelectionSet := false
		defer func() {
			if shouldRollbackNewSelection(err, provisioningComplete) && sessionSelectionSet {
				if previousSessionAgent != "" {
					_ = session.SetCurrentAgent(previousSessionAgent)
				} else {
					_ = session.ClearCurrentAgent()
				}
			}
			if shouldCleanupNewContainer(err, containerCreated, provisioningComplete, keepOnFailure) {
				fmt.Fprintf(cmd.ErrOrStderr(), "\nProvisioning failed: %v\n", err)
				fmt.Fprintf(cmd.ErrOrStderr(), "Cleaning up container '%s' (use --keep-on-failure to bypass)...\n", name)
				_ = docker.Stop(name)
				_ = docker.Remove(name)
			}
		}()

		if err := session.SetCurrentAgent(name); err != nil {
			return fmt.Errorf("could not save session state: %w", err)
		}
		sessionSelectionSet = true
		cfg.SelectedAgent = name

		if verbose || isTruthyEnv("DV_VERBOSE") {
			fmt.Fprintf(cmd.OutOrStdout(), "Resolving image for agent '%s' (image override: '%s')...\n", name, imageOverride)
		}
		// Determine which image to use
		var imgName string
		var imgCfg config.ImageConfig
		imgName, imgCfg, err = resolveImage(cfg, imageOverride)
		if err != nil {
			return err
		}
		imageTag := imgCfg.Tag
		workdir := imgCfg.Workdir

		// Local plugins are bind-mounted into plugins/<name>; no clone needed.
		if len(localPluginInputs) > 0 {
			if tpl == nil {
				tpl = &templateConfig{}
			}
			// Track plugin slots already claimed by cloned --plugin entries so a
			// local mount can't silently collide with (or clobber) a clone or
			// another local plugin that resolves to the same plugins/<name>.
			seen := map[string]string{}
			for _, p := range tpl.Plugins {
				seen[strings.TrimPrefix(p.Path, "plugins/")] = "a cloned plugin"
			}
			for _, input := range localPluginInputs {
				mount, name, mErr := resolveLocalPluginMount(input, workdir)
				if mErr != nil {
					return mErr
				}
				if prev, ok := seen[name]; ok {
					return fmt.Errorf("plugin slot plugins/%s is claimed by both %s and %q", name, prev, input)
				}
				seen[name] = fmt.Sprintf("%q", input)
				fmt.Fprintf(cmd.OutOrStdout(), "Bind-mounting local plugin %s -> %s\n", mount.Host, mount.Container)
				tpl.Mounts = append(tpl.Mounts, mount)
			}
		}

		sshAuthSock := ""
		if sshForwardMode.enabled() {
			sshAuthSock = os.Getenv("SSH_AUTH_SOCK")
			if sshAuthSock == "" {
				return fmt.Errorf("SSH forwarding mode %q requires SSH_AUTH_SOCK to be set on the host", sshForwardMode)
			}
			// Test actual SSH connectivity to GitHub (works with IdentityAgent like 1Password)
			out, err := exec.Command("ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "git@github.com").CombinedOutput()
			// ssh -T returns exit code 1 even on success ("successfully authenticated")
			if err != nil && !strings.Contains(string(out), "successfully authenticated") {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: SSH to GitHub failed. Check your SSH key setup.")
				if verbose || isTruthyEnv("DV_VERBOSE") {
					fmt.Fprintf(cmd.ErrOrStderr(), "  SSH output: %s\n", strings.TrimSpace(string(out)))
				}
			}
		}

		// Apply template-specific config changes before saving
		withoutTestDB, _ := cmd.Flags().GetBool("without-test-db")

		if tpl != nil {
			// Add copy rules, skipping ones already recorded for this agent so
			// recreating a container can't duplicate rules unboundedly.
			for _, rule := range tpl.Copy {
				rule.Agents = []string{name}
				if config.HasEquivalentCopyRule(cfg.CopyRules, rule) {
					continue
				}
				cfg.CopyRules = append(cfg.CopyRules, rule)
			}
		}

		if verbose || isTruthyEnv("DV_VERBOSE") {
			fmt.Fprintf(cmd.OutOrStdout(), "Saving config with selected agent '%s'...\n", name)
		}
		if err = config.Save(configDir, cfg); err != nil {
			return err
		}
		if templatePath != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Creating agent '%s' from image '%s' (using template: %s)...\n", name, imageTag, templatePath)
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Creating agent '%s' from image '%s'...\n", name, imageTag)
		}
		// initialize container by running a no-op command
		var templateEnvs map[string]string
		var templateMounts []docker.Mount
		if tpl != nil {
			templateEnvs = tpl.Env
			for _, m := range tpl.Mounts {
				templateMounts = append(templateMounts, docker.Mount{
					Host:      m.Host,
					Container: m.Container,
					ReadOnly:  m.ReadOnly,
				})
			}
		}
		lifecycle, err := ensureContainerRunningWithWorkdirResult(cmd, cfg, name, workdir, imageTag, imgName, false, sshAuthSock, templateEnvs, templateMounts)
		if err != nil {
			return err
		}
		containerCreated = lifecycle.Created
		if sshForwardMode.enabled() {
			if err := setupContainerSSHForwarding(cmd, name, workdir, true); err != nil {
				return err
			}
		}

		if cfg.ContainerImages == nil {
			cfg.ContainerImages = map[string]string{}
		}
		if verbose || isTruthyEnv("DV_VERBOSE") {
			fmt.Fprintf(cmd.OutOrStdout(), "Updating container-image mapping for '%s' to '%s'...\n", name, imgName)
		}
		cfg.ContainerImages[name] = imgName
		_ = config.Save(configDir, cfg)

		if tpl == nil && (prFlag > 0 || branchFlag != "") {
			tpl = &templateConfig{}
		}

		if tpl != nil {
			if prFlag > 0 {
				tpl.Discourse.PR = prFlag
			}
			if branchFlag != "" {
				tpl.Discourse.Branch = branchFlag
			}

			if err = executeTemplate(cmd, cfg, name, workdir, tpl, sshForwardMode, sshAuthSock, verbose, withoutTestDB); err != nil {
				return err
			}
		}

		provisioningComplete = true
		requestShellAgent(name)
		if sshForwardMode == sshForwardProvisioning {
			if err = sealProvisionedContainer(cmd, cfg, name, workdir, imageTag, imgName, lifecycle, templateEnvs, templateMounts); err != nil {
				return fmt.Errorf("agent was provisioned but SSH forwarding could not be removed safely: %w", err)
			}
		}

		hookCtx := hostHookContext{
			CommandName:   "new",
			ContainerName: name,
			ImageName:     imgName,
			ImageTag:      imageTag,
			Workdir:       workdir,
			HostPort:      lifecycle.HostPort,
			ContainerPort: lifecycle.ContainerPort,
			ConfigDir:     configDir,
		}
		if lifecycle.Created {
			if err = runHostHooksForContainer(cmd, cfg, hostHookPostCreate, hookCtx); err != nil {
				return err
			}
		}
		if lifecycle.Started {
			if err = runHostHooksForContainer(cmd, cfg, hostHookPostStart, hookCtx); err != nil {
				return err
			}
		}

		fmt.Fprintf(cmd.OutOrStdout(), "Agent '%s' is ready and selected.\n", name)
		return nil
	},
}

func templateNeedsSSH(tpl *templateConfig) bool {
	if tpl == nil {
		return false
	}
	if gitSpecNeedsSSH(tpl.Discourse.Repo) {
		return true
	}
	for _, plugin := range tpl.Plugins {
		if gitSpecNeedsSSH(plugin.Repo) {
			return true
		}
	}
	for _, theme := range tpl.Themes {
		if gitSpecNeedsSSH(theme.Repo) {
			return true
		}
	}
	return false
}

func shouldRollbackNewSelection(err error, provisioningComplete bool) bool {
	return err != nil && !provisioningComplete
}

func shouldCleanupNewContainer(err error, containerCreated, provisioningComplete, keepOnFailure bool) bool {
	return err != nil && containerCreated && !provisioningComplete && !keepOnFailure
}

func sealProvisionedContainer(cmd *cobra.Command, cfg config.Config, name, workdir, imageTag, imgName string, lifecycle containerLifecycleResult, templateEnvs map[string]string, templateMounts []docker.Mount) error {
	fmt.Fprintln(cmd.OutOrStdout(), "Sealing container without SSH agent access...")
	_, _ = docker.ExecOutput(name, workdir, nil, []string{"bash", "-lc", "sudo /usr/bin/sv force-stop rails ember || true"})
	if err := docker.Stop(name); err != nil {
		// If Docker cannot stop the SSH-enabled container, removing it is the only
		// reliable way to avoid leaving live access to the host agent.
		_ = docker.RemoveForce(name)
		return fmt.Errorf("stop SSH-enabled container (forced removal attempted): %w", err)
	}

	snapshotID := time.Now().UnixNano()
	snapshotImage := fmt.Sprintf("dv-provisioned-snapshot:%d", snapshotID)
	if err := docker.CommitContainerWithChanges(name, snapshotImage, []string{"ENV SSH_AUTH_SOCK="}); err != nil {
		return fmt.Errorf("snapshot provisioned container: %w; container retained stopped with SSH forwarding still configured", err)
	}
	defer docker.RemoveImageQuiet(snapshotImage)

	backupName := fmt.Sprintf("%s-dv-ssh-backup-%d", name, snapshotID)
	if err := docker.Rename(name, backupName); err != nil {
		return fmt.Errorf("preserve SSH-enabled provisioning container: %w; container retained stopped with SSH forwarding still configured", err)
	}
	rollback := func() error {
		var rollbackErrs []error
		if docker.Exists(name) {
			if err := docker.RemoveForce(name); err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("remove partial sealed container %q: %w", name, err))
			}
		}
		if docker.Exists(backupName) {
			_ = docker.Stop(backupName)
			if docker.Exists(name) {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("cannot restore SSH-enabled backup %q while container %q still exists", backupName, name))
			} else if err := docker.Rename(backupName, name); err != nil {
				rollbackErrs = append(rollbackErrs, fmt.Errorf("restore stopped SSH-enabled backup %q: %w", backupName, err))
			}
		}
		return errors.Join(rollbackErrs...)
	}
	withRollback := func(operationErr error) error {
		if rollbackErr := rollback(); rollbackErr != nil {
			return fmt.Errorf("%w; rollback also failed: %v (remove any stopped SSH-enabled backup manually)", operationErr, rollbackErr)
		}
		return fmt.Errorf("%w; provisioned container retained stopped with SSH forwarding still configured", operationErr)
	}

	labels := map[string]string{
		"com.dv.owner":      "dv",
		"com.dv.image-name": imgName,
		"com.dv.image-tag":  imageTag,
	}
	if autoStopIdle, _ := cmd.Flags().GetString("auto-stop-idle"); strings.TrimSpace(autoStopIdle) != "" {
		// Validated at flag-parse time; store as-is for idle-stop to read.
		labels[AutoStopIdleLabel] = strings.TrimSpace(autoStopIdle)
	}
	envs := map[string]string{
		"DISCOURSE_PORT": fmt.Sprintf("%d", lifecycle.HostPort),
	}
	for key, value := range templateEnvs {
		if key != "SSH_AUTH_SOCK" {
			envs[key] = value
		}
	}
	extraHosts := []string{}
	proxyHost := applyLocalProxyMetadata(cfg, name, lifecycle.HostPort, lifecycle.ContainerPort, labels, envs)
	if proxyHost != "" {
		extraHosts = append(extraHosts, proxyExtraHosts(cfg, name, proxyHost)...)
	}

	// Interpolate ${DISCOURSE_URL} etc. in template env values now that
	// applyLocalProxyMetadata has resolved the final hostname/port/scheme.
	tvars := buildTemplateVarsFromEnvs(envs)
	for k := range templateEnvs {
		if v, ok := envs[k]; ok {
			envs[k] = interpolateVars(v, tvars)
		}
	}

	if err := docker.RunDetached(name, workdir, snapshotImage, lifecycle.HostPort, lifecycle.ContainerPort, labels, envs, extraHosts, "", templateMounts); err != nil {
		return withRollback(fmt.Errorf("recreate container without SSH forwarding: %w", err))
	}
	hasMount, err := docker.ContainerHasMount(name, "/tmp/ssh-agent.sock")
	if err != nil {
		return withRollback(fmt.Errorf("verify SSH forwarding removal: %w", err))
	}
	if hasMount {
		return withRollback(fmt.Errorf("verify SSH forwarding removal: container still has /tmp/ssh-agent.sock mounted"))
	}
	envsAfterSeal, err := docker.GetContainerEnv(name)
	if err != nil {
		return withRollback(fmt.Errorf("verify SSH forwarding environment removal: %w", err))
	}
	if envsAfterSeal["SSH_AUTH_SOCK"] == "/tmp/ssh-agent.sock" {
		return withRollback(fmt.Errorf("verify SSH forwarding environment removal: SSH_AUTH_SOCK still points to the agent socket"))
	}
	if err := docker.Remove(backupName); err != nil {
		_ = docker.RemoveForce(backupName)
		if docker.Exists(backupName) {
			_ = docker.Stop(backupName)
			return fmt.Errorf("sealed container is running safely, but stopped SSH-enabled backup %q could not be removed: %w; remove it manually with docker rm -f %s", backupName, err, backupName)
		}
	}

	syncContainerHostnamesBestEffort(cmd, cfg, name)
	syncFrontendModeBestEffort(cmd, cfg, name)
	fmt.Fprintln(cmd.OutOrStdout(), "SSH agent forwarding removed.")
	return nil
}

func confirmInvalidRailsHostname(cmd *cobra.Command, name string) (bool, error) {
	if isRailsHostnameSafe(name) {
		return true, nil
	}
	errOut := cmd.ErrOrStderr()
	fmt.Fprintf(errOut, "Warning: agent name %q is not Rails hostname-safe.\n", name)
	fmt.Fprintln(errOut, "Rails host names should contain only numbers, letters, dashes, and dots.")
	return promptYesNo(cmd.InOrStdin(), errOut, "Continue anyway? (y/N): ")
}

func checkoutPR(cmd *cobra.Command, cfg config.Config, name, workdir string, prNumber int, envs docker.Envs, withoutTestDB bool) error {
	owner, repo := prSearchOwnerRepoFromContainer(cfg, name)
	if owner == "" || repo == "" {
		owner, repo = ownerRepoFromURL(cfg.DiscourseRepo)
	}
	if owner == "" || repo == "" {
		return fmt.Errorf("unable to determine repository owner/name")
	}
	prDetail, err := fetchPRDetail(owner, repo, prNumber)
	if err != nil {
		return err
	}
	branchName := prDetail.Head.Ref
	checkoutCmds := buildPRCheckoutCommands(prNumber, branchName)
	script := buildDiscourseResetScript(checkoutCmds, discourseResetScriptOpts{WithoutTestDB: withoutTestDB})
	return docker.ExecInteractive(name, workdir, envs, []string{"bash", "-lc", script})
}

func configureDiscourseRepo(cmd *cobra.Command, name, workdir, repoURL string, envs docker.Envs) error {
	fmt.Fprintf(cmd.OutOrStdout(), "Configuring Discourse repository %s...\n", repoURL)
	script := fmt.Sprintf(`
set -euo pipefail
repo_url=%s
current_url=$(git remote get-url origin 2>/dev/null || true)
if [ -z "$current_url" ]; then
  git remote add origin "$repo_url"
elif [ "$current_url" != "$repo_url" ]; then
  git remote set-url origin "$repo_url"
fi
echo "Fetching from origin..."
git fetch origin --tags --prune --force
`, shellQuote(repoURL))
	return docker.ExecInteractive(name, workdir, envs, []string{"bash", "-lc", script})
}

func checkoutBranchFromOrigin(cmd *cobra.Command, name, workdir, branchName string, envs docker.Envs) error {
	fmt.Fprintf(cmd.OutOrStdout(), "Checking out branch %s from configured origin...\n", branchName)
	script := fmt.Sprintf(`
set -euo pipefail
_branch=%s
git fetch origin "$_branch" --tags --prune --force
git checkout -B "$_branch" "origin/$_branch"
git reset --hard "origin/$_branch"
%s
%s
`, shellQuote(branchName), strings.Join(buildSchemaCacheClearCommands(), "\n"), strings.Join(buildAssetsClobberCommands(), "\n"))
	return docker.ExecInteractive(name, workdir, envs, []string{"bash", "-lc", script})
}

func checkoutBranch(cmd *cobra.Command, cfg config.Config, name, workdir, branchName string, envs docker.Envs, withoutTestDB bool) error {
	if branchName == "main" || branchName == "master" {
		fmt.Fprintf(cmd.OutOrStdout(), "Updating %s branch...\n", branchName)
		schemaClearCmds := strings.Join(buildSchemaCacheClearCommands(), "\n")
		assetClobberCmds := strings.Join(buildAssetsClobberCommands(), "\n")
		script := fmt.Sprintf(`
set -e
echo "Checking out %s..."
git reset --hard > /tmp/dv-git-reset.log 2>&1 || true
git checkout %s > /tmp/dv-git-checkout.log 2>&1
echo "Pulling latest..."
git pull > /tmp/dv-git-pull.log 2>&1
%s
%s
`, branchName, branchName, schemaClearCmds, assetClobberCmds)
		return docker.ExecInteractive(name, workdir, envs, []string{"bash", "-lc", script})
	}
	checkoutCmds := buildBranchCheckoutCommands(branchName)
	script := buildDiscourseResetScript(checkoutCmds, discourseResetScriptOpts{WithoutTestDB: withoutTestDB})
	return docker.ExecInteractive(name, workdir, envs, []string{"bash", "-lc", script})
}

func uniqueAgentName(base string) string {
	if base == "" {
		return ""
	}
	name := base
	for i := 2; docker.Exists(name); i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	return name
}

func runMaintenance(cmd *cobra.Command, name, workdir string, envList docker.Envs, withoutTestDB bool) error {
	fmt.Fprintf(cmd.OutOrStdout(), "Running maintenance (bundle, migrate)...\n")
	script := buildMaintenanceScript(withoutTestDB)
	return docker.ExecInteractive(name, workdir, envList, []string{"bash", "-lc", script})
}

func buildMaintenanceScript(withoutTestDB bool) string {
	lines := []string{
		"set -e",
		"trap 'echo \"Error occurred. Check $FAILED_LOG inside the container for details.\"; exit 1' ERR",
		"",
		"echo \"Bundling...\"",
		"FAILED_LOG=/tmp/dv-bundle.log",
		"bundle install > $FAILED_LOG 2>&1",
		"",
	}
	lines = append(lines, buildPostgresReadinessCommands()...)
	lines = append(lines, "")

	if withoutTestDB {
		lines = append(lines,
			"echo \"Migrating dev...\"",
			"FAILED_LOG=/tmp/dv-migrate-dev.log",
			"bin/rake db:migrate > $FAILED_LOG 2>&1",
		)
	} else {
		// Dev and test target separate databases, and Discourse sets
		// dump_schema_after_migration = false, so the two migrations share no
		// mutable files and can run concurrently. Each logs to its own file; we
		// wait for both and report whichever failed.
		lines = append(lines,
			"echo \"Migrating dev and test...\"",
			"bin/rake db:migrate > /tmp/dv-migrate-dev.log 2>&1 &",
			"dev_pid=$!",
			"RAILS_ENV=test bin/rake db:migrate > /tmp/dv-migrate-test.log 2>&1 &",
			"test_pid=$!",
			"dev_rc=0",
			"wait $dev_pid || dev_rc=$?",
			"test_rc=0",
			"wait $test_pid || test_rc=$?",
			"if [ $dev_rc -ne 0 ] || [ $test_rc -ne 0 ]; then",
			"  echo \"Migration failed.\"",
			"  if [ $dev_rc -ne 0 ]; then echo \"--- dev (/tmp/dv-migrate-dev.log) ---\"; cat /tmp/dv-migrate-dev.log; fi",
			"  if [ $test_rc -ne 0 ]; then echo \"--- test (/tmp/dv-migrate-test.log) ---\"; cat /tmp/dv-migrate-test.log; fi",
			"  exit 1",
			"fi",
		)
	}

	lines = append(lines,
		"",
		"echo \"Maintenance successful.\"",
	)
	return strings.Join(lines, "\n")
}

func executeTemplate(cmd *cobra.Command, cfg config.Config, name, workdir string, tpl *templateConfig, sshForwardMode sshForwardMode, sshAuthSock string, verbose bool, withoutTestDB bool) (err error) {
	// 1. Env variables
	envList := collectEnvPassthrough(cfg)
	templateVars := buildTemplateVars(cfg, name)
	for k, v := range templateVars {
		envList = append(envList, fmt.Sprintf("%s=%s", k, v))
	}
	if len(tpl.Env) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Setting environment variables...\n")
		for k, v := range tpl.Env {
			envList = append(envList, fmt.Sprintf("%s=%s", k, interpolateVars(v, templateVars)))
		}
	}

	// 1.5 SSH Forwarding environment
	if sshForwardMode.enabled() && sshAuthSock != "" {
		envList = append(envList, "SSH_AUTH_SOCK=/tmp/ssh-agent.sock")
	}

	// 2. Maintenance Mode: Stop Services
	defer stopServicesForProvisioning(cmd, name, workdir)()

	// 3. Discourse repository/branch/PR foundation
	if tpl.Discourse.Repo != "" {
		if err := configureDiscourseRepo(cmd, name, workdir, tpl.Discourse.Repo, envList); err != nil {
			return err
		}
	}
	if tpl.Discourse.PR != 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Checking out PR %d...\n", tpl.Discourse.PR)
		if err := checkoutPR(cmd, cfg, name, workdir, tpl.Discourse.PR, envList, withoutTestDB); err != nil {
			return err
		}
	} else if tpl.Discourse.Branch != "" {
		if tpl.Discourse.Repo != "" {
			if err := checkoutBranchFromOrigin(cmd, name, workdir, tpl.Discourse.Branch, envList); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Checking out branch %s...\n", tpl.Discourse.Branch)
			if err := checkoutBranch(cmd, cfg, name, workdir, tpl.Discourse.Branch, envList, withoutTestDB); err != nil {
				return err
			}
		}
	}

	// 4. Repository Operations (Plugins)
	if len(tpl.Plugins) > 0 && (verbose || isTruthyEnv("DV_VERBOSE")) {
		// Test SSH connectivity inside container
		fmt.Fprintf(cmd.OutOrStdout(), "Testing SSH inside container...\n")
		testCmd := "echo \"SSH_AUTH_SOCK=$SSH_AUTH_SOCK\"; ls -la $SSH_AUTH_SOCK 2>&1 || echo 'Socket not found'; ssh -T -o BatchMode=yes -o ConnectTimeout=5 git@github.com 2>&1 || true"
		_ = docker.ExecInteractive(name, workdir, envList, []string{"bash", "-lc", testCmd})
	}
	if err := installPlugins(cmd, name, workdir, envList, tpl.Plugins); err != nil {
		return err
	}

	// 4.5. Copy configured files (credentials, etc.) into the container according to template rules
	// This happens after plugins are cloned but before bundle/migrate
	// so that any copied credentials are available for subsequent operations
	for _, rule := range tpl.Copy {
		// Expand host path to handle ~, env vars, and relative paths
		expandedHostPaths := expandHostSources(rule.Host)
		if len(expandedHostPaths) == 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: no files found matching %s\n", rule.Host)
			continue
		}

		for _, hostPath := range expandedHostPaths {
			fmt.Fprintf(cmd.OutOrStdout(), "Copying %s to %s...\n", hostPath, rule.Container)
			if err := copyHostToContainer(hostPath, rule.Container, name, verbose); err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to copy %s: %v\n", hostPath, err)
			}
		}
	}

	// 5. Maintenance (Bundle and Migrate)
	// Now that core is foundation-ed and plugins are cloned, we bundle and migrate.
	if err := runMaintenance(cmd, name, workdir, envList, withoutTestDB); err != nil {
		return err
	}

	// 6. Start Services
	// Only block on the HTTP health check when a later step needs a live
	// Rails/API (site settings, themes, on_create commands, MCP). With none of
	// those, the wait is dead time: services are started either way and finish
	// booting in the background.
	needsHealth := len(tpl.Settings) > 0 || len(tpl.Themes) > 0 || len(tpl.OnCreate) > 0 || len(tpl.MCP) > 0
	if needsHealth {
		fmt.Fprintf(cmd.OutOrStdout(), "Provisioning complete. Starting Discourse and waiting for it to be ready...\n")
	} else {
		fmt.Fprintf(cmd.OutOrStdout(), "Provisioning complete. Starting Discourse...\n")
	}
	startScript := "sudo /usr/bin/sv start rails ember || true"
	if _, err = docker.ExecOutput(name, workdir, nil, []string{"bash", "-lc", startScript}); err != nil {
		return fmt.Errorf("failed to start services: %w", err)
	}

	// Wait for health check (max 120s) only when a subsequent step requires it.
	if needsHealth {
		// Hit Rails directly.
		healthCmd := "timeout 120 bash -c 'until curl -s -f http://localhost:3000/srv/status > /dev/null 2>&1; do sleep 2; done' || exit 1"
		if _, err = docker.ExecOutput(name, workdir, nil, []string{"bash", "-lc", healthCmd}); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: Discourse did not become healthy within 120s. Some settings might fail.\n")
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Discourse is ready.\n")
		}
	}

	// 8. Post-Boot Configuration (Settings, Themes, MCP)
	// These require the API or a healthy Rails environment

	// Site Settings
	if len(tpl.Settings) > 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "Applying site settings...\n")
		if err = ApplySiteSettings(cmd, cfg, name, tpl.Settings, envList, false, "template"); err != nil {
			return fmt.Errorf("failed to apply site settings: %w", err)
		}
	}

	// Themes
	for _, t := range tpl.Themes {
		if t.Enabled == nil {
			t.Enabled = boolPtr(true)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Installing theme %s...\n", t.Repo)
		dataDir, _ := xdg.DataDir()
		configDir, _ := xdg.ConfigDir()
		ctx := themeCommandContext{
			cfg:           &cfg,
			configDir:     configDir,
			containerName: name,
			discourseRoot: workdir,
			dataDir:       dataDir,
			verbose:       verbose || isTruthyEnv("DV_VERBOSE"),
			envs:          envList,
		}

		if err := handleThemeClone(cmd, ctx, t); err != nil {
			return fmt.Errorf("failed to install theme %s: %w", t.Repo, err)
		}
	}

	// On Create Commands (run last so themes/settings are available)
	for i, c := range tpl.OnCreate {
		fmt.Fprintf(cmd.OutOrStdout(), "Running on_create command: %s...\n", c)
		var actualCmd string
		if verbose || isTruthyEnv("DV_VERBOSE") {
			actualCmd = c
		} else {
			// Redirecting to a log file inside the container to avoid noise.
			// The `: >> file;` prefix and `; : >> file` suffix prevent a mysterious
			// double-execution bug in bash login shells when running single commands
			// with output redirection via docker exec.
			logFile := fmt.Sprintf("/tmp/dv-on-create-%d.log", i)
			actualCmd = fmt.Sprintf(": >> %s; %s >> %s 2>&1; : >> %s", logFile, c, logFile, logFile)
		}

		if err = docker.ExecInteractive(name, workdir, envList, []string{"bash", "-lc", actualCmd}); err != nil {
			if !verbose && !isTruthyEnv("DV_VERBOSE") {
				logFile := fmt.Sprintf("/tmp/dv-on-create-%d.log", i)
				fmt.Fprintf(cmd.ErrOrStderr(), "on_create command failed. Log content:\n")
				if logContent, logErr := docker.ExecOutput(name, workdir, nil, []string{"cat", logFile}); logErr == nil {
					fmt.Fprintln(cmd.ErrOrStderr(), logContent)
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "(Could not read log file: %v)\n", logErr)
				}
			}
			return fmt.Errorf("on_create command failed: %s: %w", c, err)
		}
	}

	// MCP
	for _, m := range tpl.MCP {
		fmt.Fprintf(cmd.OutOrStdout(), "Configuring MCP %s...\n", m.Name)
		mcpCfg := mcpConfiguration{
			name: m.Name,
		}
		if m.Command != "" {
			// Custom MCP
			mcpCfg.registrationCmd = fmt.Sprintf("claude mcp add -s user %s -- %s %s", m.Name, m.Command, strings.Join(m.Args, " "))
			mcpCfg.codexCommand = m.Command
			mcpCfg.codexArgs = m.Args
			mcpCfg.geminiCommand = m.Command
			mcpCfg.geminiArgs = m.Args
			if err = configureMCP(cmd, name, workdir, envList, mcpCfg); err != nil {
				return fmt.Errorf("failed to configure custom MCP %s: %w", m.Name, err)
			}
		} else {
			// Stock MCP (playwright, discourse, chrome-devtools)
			switch m.Name {
			case "playwright":
				if err = configurePlaywrightMCP(cmd, name, workdir, envList); err != nil {
					return err
				}
			case "discourse":
				if err = configureDiscourseMCP(cmd, name, workdir, envList); err != nil {
					return err
				}
			case "chrome-devtools":
				if err = configureChromeDevToolsMCP(cmd, name, workdir, envList); err != nil {
					return err
				}
			default:
				return fmt.Errorf("unknown stock MCP: %s", m.Name)
			}
		}
	}

	return nil
}

func init() {
	newCmd.Flags().String("image", "", "Image to use (defaults to selected image)")
	newCmd.Flags().String("template", "", "Path or HTTP(S) URL of a template YAML file")
	newCmd.Flags().String("ssh-forward", "", "SSH agent forwarding mode: off, provisioning, or always (overrides template)")
	newCmd.Flags().Bool("keep-on-failure", false, "Keep the container even if provisioning fails")
	newCmd.Flags().BoolP("verbose", "v", false, "Print verbose debugging output")
	newCmd.Flags().String("pr", "", "PR number or search query to checkout")
	newCmd.Flags().String("branch", "", "Branch to checkout")
	newCmd.Flags().StringArray("plugin", nil, "Clone plugin into the new agent (NAME, OWNER/REPO, or git URL; repeatable)")
	newCmd.Flags().StringArray("plugin-local", nil, "Bind-mount a local plugin directory into the new agent (PATH to a plugin repo; repeatable)")
	newCmd.Flags().StringArray("theme", nil, "Install and enable theme/component (NAME, OWNER/REPO[#PR], git URL, or GitHub PR URL; repeatable)")
	newCmd.Flags().Bool("without-test-db", false, "Skip test database migration during provisioning")
	newCmd.Flags().String("auto-stop-idle", "", "Idle window for 'dv idle-stop' auto-shutdown, e.g. 2h, 90m, 1d")
	_ = newCmd.RegisterFlagCompletionFunc("ssh-forward", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		return []string{"off", "provisioning", "always"}, cobra.ShellCompDirectiveNoFileComp
	})

	newCmd.RegisterFlagCompletionFunc("pr", func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		configDir, err := xdg.ConfigDir()
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		cfg, err := config.LoadOrCreate(configDir)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		owner, repo := ownerRepoFromURL(cfg.DiscourseRepo)
		return SuggestPRNumbers(owner, repo, toComplete)
	})
}
