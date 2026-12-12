package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	heph "github.com/heph-ie/hephaestus/internal/client"
	"github.com/heph-ie/hephaestus/pkg/api"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"
)

func devCommand(client func() (*heph.Client, error)) *cobra.Command {
	dev := &cobra.Command{Use: "dev", Aliases: []string{"devpod"}, Short: "Manage interactive development pods"}
	var req api.CreateDevPodRequest
	var noGit bool
	var applyStorage func(*api.WorkloadStorage) error
	var readProfile func() (launchProfile, error)
	create := &cobra.Command{Use: "create [name]", Short: "Create a development pod", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := client()
		if err != nil {
			return err
		}
		input := req
		if len(args) == 1 {
			if cmd.Flags().Changed("name") {
				return fmt.Errorf("specify the DevPod name as an argument or with --name")
			}
			input.Name = args[0]
		}
		profile, err := readProfile()
		if err != nil {
			return err
		}
		profile.apply(cmd, &input.Flavor, &input.Image, &input.Group, &input.Env, &input.WorkloadStorage)
		if err := applyUserDefaults(cmd, &input.Flavor, &input.Image); err != nil {
			return err
		}
		if input.Group, err = resolveGroup(cmd, input.Group); err != nil {
			return err
		}
		if !cmd.Flags().Changed("port") {
			input.Ports = profile.Ports
		}
		if !cmd.Flags().Changed("on-idle") {
			input.OnIdle = profile.OnIdle
		}
		if !cmd.Flags().Changed("idle-timeout-minutes") {
			input.IdleTimeoutMinutes = profile.IdleTimeoutMinutes
		}
		if !cmd.Flags().Changed("max-runtime-minutes") {
			input.MaxRuntimeMinutes = profile.MaxRuntimeMinutes
		}
		if cmd.Flags().Changed("on-idle") && input.OnIdle == "" {
			return fmt.Errorf("--on-idle must be stop, delete, or off")
		}
		if err := applyStorage(&input.WorkloadStorage); err != nil {
			return err
		}
		ctx := cmd.Context()
		// A checkout in the working directory rides along: the DevPod clones its origin at the
		// current commit. Outside a checkout the DevPod starts empty, as before; a checkout
		// whose origin cannot map to an HTTP(S) clone URL says so instead of starting empty.
		var gitAttached bool
		if _, originErr := heph.GitOrigin(ctx, "."); originErr == nil {
			repo, gitErr := heph.GitContext(ctx, ".", false)
			switch {
			case gitErr != nil:
				if !noGit {
					fmt.Fprintf(cmd.ErrOrStderr(), "Creating without a clone: this checkout's origin cannot serve a clone (%v)\n", gitErr)
				}
			case noGit:
				fmt.Fprintln(cmd.ErrOrStderr(), "Creating without a clone: --no-git")
			case input.MountWorkspace != nil && !*input.MountWorkspace:
				return fmt.Errorf("this checkout cannot clone into the DevPod without the workspace mount; retry with --mount-workspace or create without it using --no-git")
			default:
				input.Git = &api.GitContext{RepoURL: repo.RepoURL, CommitSHA: repo.CommitSHA}
				ctx = submissionGitContext(cmd, ".", repo.RepoURL)
				gitAttached = true
			}
		}
		result, err := c.CreateDevPod(ctx, input)
		if err != nil && gitAttached {
			// A checkout the server refuses to clone (host outside git.allowed_hosts, mount
			// policy) reads as a checkout problem, not a DevPod one.
			var apiErr api.Error
			if errors.As(err, &apiErr) && apiErr.Code == "INVALID_ARGUMENT" && strings.Contains(strings.ToLower(apiErr.Message), "git") {
				return fmt.Errorf("%w (to create an empty DevPod instead, pass --no-git)", err)
			}
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(profile.Setup) != "" {
			if err := setupDevPod(cmd, c, result.Name, profile.Setup); err != nil {
				return fmt.Errorf("DevPod %q was created but setup failed: %w", result.Name, err)
			}
		}
		return printOutput(cmd, result)
	}}
	flags := create.Flags()
	flags.StringVar(&req.Name, "name", "", "DevPod name")
	flags.StringVar(&req.Flavor, "flavor", "", "compute flavor")
	flags.StringVar(&req.Image, "image", "", "workload image")
	flags.StringVar(&req.Group, "group", "", "group to charge and queue under (default: heph.yaml, default_group, then your default group on the server)")
	flags.StringArrayVar(&req.Datasets, "dataset", nil, "dataset to mount (repeatable)")
	flags.StringToStringVar(&req.Env, "env", nil, "environment variables as KEY=VALUE")
	flags.IntSliceVar(&req.Ports, "port", nil, "container ports to expose")
	flags.SetNormalizeFunc(normalizeDevPodFlags)
	flags.StringVar(&req.OnIdle, "on-idle", "", "idle policy (stop, delete, or off)")
	flags.IntVar(&req.IdleTimeoutMinutes, "idle-timeout-minutes", 0, "idle timeout in minutes (alias: --idle-timeout)")
	flags.IntVar(&req.MaxRuntimeMinutes, "max-runtime-minutes", 0, "maximum running time in minutes (alias: --max-runtime, 0 uses the server default, negative turns the limit off)")
	flags.BoolVar(&noGit, "no-git", false, "create an empty DevPod even when the working directory is a Git checkout")
	applyStorage = workloadStorageFlags(create)
	readProfile = profileFlags(create)
	dev.AddCommand(create, jsonCommand(client, "ls", "List development pods", (*heph.Client).ListDevPods))
	devDelete := namedCommand(client, "delete", "Delete a development pod", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
		uid, _ := cmd.Flags().GetString("uid")
		return printDeletion(cmd, "name", name, c.DeleteDevPod(ctx, name, uid))
	})
	devDelete.Flags().String("uid", "", "require this live DevPod UID")
	dev.AddCommand(devDelete)
	dev.AddCommand(namedCommand(client, "shell", "Open an interactive terminal", func(_ context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
		req := api.DevPodExecRequest{Command: []string{"/bin/sh", "-c", `if command -v bash >/dev/null 2>&1; then exec bash -i; fi; exec /bin/sh -i`}}
		return streamDevPodCommand(cmd, c, name, req, true, true)
	}))
	dev.AddCommand(&cobra.Command{Use: "port-forward name localPort:remotePort", Short: "Forward a development HTTP or WebSocket service to loopback",
		Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
			a, b, ok := strings.Cut(args[1], ":")
			local, e1 := strconv.ParseUint(a, 10, 16)
			remote, e2 := strconv.ParseUint(b, 10, 16)
			if !ok || e1 != nil || e2 != nil || local == 0 || remote < 1024 {
				return fmt.Errorf("expected localPort:remotePort with a remote port between 1024 and 65535")
			}
			c, err := client()
			if err != nil {
				return err
			}
			return c.PortForward(cmd.Context(), args[0], int(local), int(remote), cmd.OutOrStdout())
		}})
	var follow bool
	var tail int
	logs := namedCommand(client, "logs", "Read DevPod logs", func(ctx context.Context, c *heph.Client, cmd *cobra.Command, name string) error {
		err := c.DevPodLogs(ctx, name, tail, follow, cmd.OutOrStdout())
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	})
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow logs as they arrive")
	logs.Flags().IntVar(&tail, "tail", api.DefaultTailLines, "number of lines to read")
	dev.AddCommand(logs)
	dev.AddCommand(devWaitCommand(client))
	addDevPodLifecycleCommands(dev, client)
	return dev
}

// devWaitCommand waits until a DevPod settles: Running, or stopped for any reason. A timed-out
// wait exits 124 like the job wait, and a uid pins the instance so the continued wait cannot
// follow a same-name rebuild.
func devWaitCommand(client func() (*heph.Client, error)) *cobra.Command {
	var waitTimeout time.Duration
	var uid string
	wait := &cobra.Command{
		Use: "wait name", Short: "Wait for a development pod to settle", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if waitTimeout < 0 {
				return fmt.Errorf("--wait-timeout must be non-negative")
			}
			c, err := client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if waitTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, waitTimeout)
				defer cancel()
			}
			pod, err := c.WaitDevPod(ctx, args[0], uid, 0)
			if err != nil && !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			if printErr := printOutput(cmd, pod); printErr != nil {
				return printErr
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return &exitError{code: waitTimedOut, err: fmt.Errorf("wait timed out for development pod %q", args[0])}
			}
			return nil
		},
	}
	wait.Flags().DurationVar(&waitTimeout, "wait-timeout", 0, "maximum time to wait (0 means unlimited)")
	wait.Flags().StringVar(&uid, "uid", "", "require this live DevPod UID")
	return wait
}

// setupDevPod runs the setup once the new DevPod is ready. OpenExec waits for readiness, and the
// script is never started again once it has run or failed.
func setupDevPod(cmd *cobra.Command, c *heph.Client, name, script string) error {
	conn, err := c.OpenExec(cmd.Context(), name, api.DevPodExecRequest{Command: []string{"/bin/sh", "-c", script}}, false, false)
	if err != nil {
		return err
	}
	return runTerminal(cmd.Context(), nil, cmd.ErrOrStderr(), cmd.ErrOrStderr(), conn, false)
}

func streamDevPodCommand(cmd *cobra.Command, c *heph.Client, name string, req api.DevPodExecRequest, stdin, tty bool) error {
	conn, err := c.OpenExec(cmd.Context(), name, req, stdin, tty)
	if err != nil {
		return err
	}
	var input io.Reader
	if stdin {
		input = cmd.InOrStdin()
	}
	return runTerminal(cmd.Context(), input, cmd.OutOrStdout(), cmd.ErrOrStderr(), conn, tty)
}

func runTerminal(ctx context.Context, input io.Reader, output, stderr io.Writer, conn *websocket.Conn, tty bool) error {
	defer conn.Close()
	fd := -1
	if file, ok := input.(*os.File); tty && ok && term.IsTerminal(int(file.Fd())) {
		fd = int(file.Fd())
		saved, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer term.Restore(fd, saved)
	} else if file, ok := output.(*os.File); tty && ok && term.IsTerminal(int(file.Fd())) {
		fd = int(file.Fd())
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var data <-chan []byte
	if input != nil {
		frames := make(chan []byte)
		data = frames
		go func() {
			defer close(frames)
			buf := make([]byte, 8192)
			for {
				n, err := input.Read(buf)
				if n > 0 {
					select {
					case frames <- append([]byte(nil), buf[:n]...):
					case <-ctx.Done():
						return
					}
				}
				if err != nil || ctx.Err() != nil {
					return
				}
			}
		}()
	}
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		send := func(msg api.TerminalMessage) bool {
			_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			return conn.WriteJSON(msg) == nil
		}
		width, height := 0, 0
		resize := func() bool {
			if fd < 0 {
				return true
			}
			w, h, _ := term.GetSize(fd)
			if w <= 0 || h <= 0 || w > 65535 || h > 65535 || (w == width && h == height) {
				return true
			}
			width, height = w, h
			return send(api.TerminalMessage{Type: "resize", Width: uint16(w), Height: uint16(h)})
		}
		defer conn.Close()
		if !resize() {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !resize() {
					return
				}
			case buf, ok := <-data:
				msg := api.TerminalMessage{Type: "stdin", Data: buf}
				if !ok {
					data = nil
					msg.Type = "stdin-eof"
				}
				if !send(msg) {
					return
				}
			}
		}
	}()
	for {
		var msg api.TerminalMessage
		err := conn.ReadJSON(&msg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("DevPod command interrupted before completion: %w", err)
		}
		switch msg.Type {
		case "done":
			return nil
		case "stdout":
			if _, err := output.Write(msg.Data); err != nil {
				return err
			}
		case "stderr":
			if _, err := stderr.Write(msg.Data); err != nil {
				return err
			}
		case "error":
			// The remote exit code rides its own field: nil or 0 and a negative one (a signal)
			// both end as exit 1, the rest forwards the remote status.
			code := 1
			if msg.ExitCode != nil && *msg.ExitCode > 0 {
				code = *msg.ExitCode
			}
			return &exitError{code: code, err: errors.New(msg.Message)}
		}
	}
}

func normalizeDevPodFlags(_ *pflag.FlagSet, name string) pflag.NormalizedName {
	switch name {
	case "idle-timeout":
		return "idle-timeout-minutes"
	case "max-runtime":
		return "max-runtime-minutes"
	}
	return pflag.NormalizedName(name)
}
