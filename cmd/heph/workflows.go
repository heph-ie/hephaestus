package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	heph "github.com/heph-ie/hephaestus/internal/client"
	"github.com/heph-ie/hephaestus/pkg/api"
	"github.com/spf13/cobra"
)

func workflowCommand(client func() (*heph.Client, error)) *cobra.Command {
	command := &cobra.Command{Use: "workflow", Short: "Manage Argo pipelines"}
	var req api.SubmitWorkflowRequest
	var applyStorage func(*api.WorkloadStorage) error
	var manifest, specFile, workdir string
	var dirty bool
	var submitWait bool
	var submitWaitTimeout time.Duration
	var readProfile func() (launchProfile, error)
	submit := &cobra.Command{Use: "submit", Short: "Submit a workflow from a manifest or spec", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if submitWaitTimeout < 0 || (cmd.Flags().Changed("wait-timeout") && !submitWait) {
			return fmt.Errorf("--wait-timeout must be non-negative and requires --wait")
		}
		if (manifest == "") == (specFile == "") {
			return fmt.Errorf("specify exactly one of --manifest or --spec")
		}
		input := req
		if manifest != "" {
			data, err := os.ReadFile(manifest)
			if err != nil {
				return err
			}
			input.ManifestYAML = string(data)
		} else {
			file, err := os.Open(specFile)
			if err != nil {
				return err
			}
			defer file.Close()
			decoder := json.NewDecoder(file)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&input); err != nil {
				return err
			}
			if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
				return fmt.Errorf("workflow spec must contain one JSON object")
			}
		}
		flags := cmd.Flags()
		if flags.Changed("name") {
			input.Name = req.Name
		}
		if flags.Changed("flavor") {
			input.Flavor = req.Flavor
		}
		if flags.Changed("image") {
			input.Image = req.Image
		}
		if flags.Changed("dataset") {
			input.Datasets = req.Datasets
		}
		if flags.Changed("group") {
			input.Group = req.Group
		}
		profile, err := readProfile()
		if err != nil {
			return err
		}
		if input.Flavor != "" {
			profile.Flavor = input.Flavor
		}
		if input.Image != "" {
			profile.Image = input.Image
		}
		if input.Group != "" {
			profile.Group = input.Group
		}
		if input.SHMSize != "" {
			profile.SHMSize = input.SHMSize
		}
		if input.ScratchSize != "" {
			profile.ScratchSize = input.ScratchSize
		}
		if input.MountWorkspace != nil {
			profile.MountWorkspace = input.MountWorkspace
		}
		if input.Mounts != nil {
			profile.Mounts = nil
		}
		if input.EnvSecrets != nil && !flags.Changed("env-secret") {
			profile.EnvSecrets = input.EnvSecrets
		}
		profile.apply(cmd, &input.Flavor, &input.Image, &input.Group, &input.Env, &input.WorkloadStorage)
		if flags.Changed("env") {
			if input.Env == nil {
				input.Env = make(map[string]string)
			}
			for key, value := range req.Env {
				input.Env[key] = value
			}
		}
		if err := applyUserDefaults(cmd, &input.Flavor, &input.Image); err != nil {
			return err
		}
		if input.Group, err = resolveGroup(cmd, input.Group); err != nil {
			return err
		}
		if dirty && workdir == "" {
			return fmt.Errorf("--dirty requires --working-dir")
		}
		if workdir != "" {
			git, err := heph.GitContext(cmd.Context(), workdir, dirty)
			if err != nil {
				return err
			}
			input.RepoURL, input.Commit, input.Patch = git.RepoURL, git.CommitSHA, git.Patch
		}
		if err := applyStorage(&input.WorkloadStorage); err != nil {
			return err
		}
		c, err := client()
		if err != nil {
			return err
		}
		ctx := cmd.Context()
		if workdir != "" {
			ctx = submissionGitContext(cmd, workdir, input.RepoURL)
		}
		result, err := c.SubmitWorkflow(ctx, input)
		if err != nil {
			return err
		}
		if submitWait {
			// The wait pins the submitted run: a same-name rebuild cannot hijack it.
			return waitForWorkflow(cmd.Context(), cmd, c, result.Name, result.UID, submitWaitTimeout)
		}
		return printOutput(cmd, result)
	}}
	flags := submit.Flags()
	flags.BoolVar(&submitWait, "wait", false, "wait for the workflow to finish")
	flags.DurationVar(&submitWaitTimeout, "wait-timeout", 0, "maximum time to wait after submission (0 means unlimited)")
	flags.StringVarP(&manifest, "manifest", "f", "", "Argo Workflow YAML or JSON file")
	flags.StringVar(&specFile, "spec", "", "JSON request file containing steps or dag")
	flags.StringVar(&req.Name, "name", "", "workflow name")
	flags.StringVar(&req.Flavor, "flavor", "", "compute flavor")
	flags.StringVar(&req.Image, "image", "", "default workload image")
	flags.StringVar(&req.Group, "group", "", "group to charge and queue under (default: the spec, heph.yaml, default_group, then your default group on the server)")
	flags.StringArrayVar(&req.Datasets, "dataset", nil, "dataset to mount (repeatable)")
	flags.StringToStringVar(&req.Env, "env", nil, "environment variables as KEY=VALUE")
	flags.StringVar(&workdir, "working-dir", "", "local Git working directory")
	flags.BoolVar(&dirty, "dirty", false, "include tracked staged and unstaged changes")
	applyStorage = workloadStorageFlags(submit)
	readProfile = profileFlags(submit)
	var follow bool
	var node string
	var tail int
	logs := namedCommand(client, "logs", "Read workflow node logs", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
		err := c.WorkflowLogs(ctx, name, node, tail, follow, cmd.OutOrStdout())
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	})
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs as they arrive")
	logs.Flags().StringVar(&node, "node", "", "node ID, name, or display name")
	logs.Flags().IntVar(&tail, "tail", api.DefaultTailLines, "number of lines to read per node")
	list := jsonCommand(client, "ps", "List workflows", (*heph.Client).ListWorkflows)
	list.Aliases = []string{"ls"}
	var waitTimeout time.Duration
	var uid string
	wait := namedCommand(client, "wait", "Wait for a workflow to finish", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
		if waitTimeout < 0 {
			return fmt.Errorf("--wait-timeout must be non-negative")
		}
		return waitForWorkflow(ctx, cmd, c, name, uid, waitTimeout)
	})
	wait.Flags().DurationVar(&waitTimeout, "wait-timeout", 0, "maximum time to wait (0 means unlimited)")
	wait.Flags().StringVar(&uid, "uid", "", "require this live workflow UID")
	command.AddCommand(submit, logs, list, wait,
		namedCommand(client, "get", "Show workflow and node status", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
			result, err := c.GetWorkflow(ctx, name)
			if err != nil {
				return err
			}
			return printOutput(cmd, result)
		}),
		namedCommand(client, "cancel", "Terminate a workflow and retain its record", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
			if err := c.CancelWorkflow(ctx, name); err != nil {
				return err
			}
			return printStatus(cmd, "Termination requested for "+name+".", map[string]string{"name": name, "status": "termination_requested"})
		}),
		namedCommand(client, "delete", "Delete a workflow", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
			return printDeletion(cmd, "name", name, c.DeleteWorkflow(ctx, name))
		}),
	)
	return command
}

// waitForWorkflow waits for a workflow, prints the latest state, and maps a local timeout to
// exit 124 like the job wait. A uid pins the run: a same-name rebuild answers CONFLICT instead
// of silently following the new one.
func waitForWorkflow(ctx context.Context, cmd *cobra.Command, c *heph.Client, name, uid string, timeout time.Duration) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	ctx = api.WithExpectedJobUID(ctx, uid)
	result, err := c.WaitWorkflowWindow(ctx, name, 0)
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("waiting for workflow %q: %w", name, err)
	}
	if err := printOutput(cmd, result); err != nil {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &exitError{code: waitTimedOut, err: fmt.Errorf("wait timed out for workflow %q", name)}
	}
	if result.Status != "Succeeded" {
		return fmt.Errorf("workflow %q ended with status %s", result.Name, result.Status)
	}
	return nil
}

func namedCommand(client func() (*heph.Client, error), use, short string, run func(context.Context, *heph.Client, *cobra.Command, string) error) *cobra.Command {
	return &cobra.Command{Use: use + " name", Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := client()
		if err != nil {
			return err
		}
		return run(cmd.Context(), c, cmd, args[0])
	}}
}
