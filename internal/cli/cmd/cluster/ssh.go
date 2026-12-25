// Copyright 2022 Namespace Labs Inc; All rights reserved.
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"

	c "github.com/containerd/console"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/term"
	"namespacelabs.dev/foundation/framework/console/termios"
	"namespacelabs.dev/foundation/internal/cli/fncobra"
	"namespacelabs.dev/foundation/internal/console"
	con "namespacelabs.dev/foundation/internal/console"
	"namespacelabs.dev/foundation/internal/executor"
	"namespacelabs.dev/foundation/internal/fnapi"
	"namespacelabs.dev/foundation/internal/fnerrors"
	"namespacelabs.dev/foundation/internal/providers/nscloud/api"
	"namespacelabs.dev/integrations/api/compute"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
)

func NewSshCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ssh [instance-id] [command]",
		Short: "Start an SSH session.",
		Args:  cobra.ArbitraryArgs,
	}

	tag := cmd.Flags().String("unique_tag", "", "If specified, creates an instance with the specified unique tag.")
	oneshot := cmd.Flags().Bool("oneshot", false, "If specified, a temporary instance will be created and destroyed upon disconnection.")
	sshAgent := cmd.Flags().BoolP("ssh_agent", "A", false, "If specified, forwards the local SSH agent.")
	forcePty := cmd.Flags().BoolP("force-pty", "t", false, "Force pseudo-terminal allocation.")
	disablePty := cmd.Flags().BoolP("disable-pty", "T", false, "Disable pseudo-terminal allocation.")

	waitTimeout := fncobra.Duration(cmd.Flags(), "wait_timeout", time.Minute, "For how long to wait until the instance becomes ready.")
	cmd.Flags().MarkHidden("wait_timeout")

	user := cmd.Flags().String("user", "", "The user to connect as.")
	cmd.Flags().MarkHidden("user")

	container := cmd.Flags().String("container_name", "", "The name of the container to SSH to. If no container is specified, ssh to the instance environment.")
	sidecar := cmd.Flags().String("sidecar", "", "Connect to a named instance sidecar, e.g. router.")
	cmd.MarkFlagsMutuallyExclusive("sidecar", "container_name")
	cmd.MarkFlagsMutuallyExclusive("sidecar", "user")
	cmd.MarkFlagsMutuallyExclusive("sidecar", "oneshot")
	cmd.MarkFlagsMutuallyExclusive("sidecar", "unique_tag")

	cmd.RunE = fncobra.RunE(func(ctx context.Context, args []string) error {
		if cmd.Flags().Changed("sidecar") && strings.TrimSpace(*sidecar) == "" {
			return errors.New("--sidecar requires a name")
		}
		if *forcePty && *disablePty {
			return errors.New("Can not use -t and -T")
		}

		sshOpts := InlineSshOpts{
			User:            *user,
			ForwardSshAgent: *sshAgent,
			ForcePty:        *forcePty,
			DisablePty:      *disablePty,
			ContainerName:   *container,
			Sidecar:         *sidecar,
		}

		if *tag != "" {
			if *container != "" {
				return fnerrors.BadInputError("--container_name is not compatible with --tag")
			}

			opts := api.CreateInstanceOpts{
				KeepAtExit:      true,
				Purpose:         fmt.Sprintf("Manually created for ssh (%s)", *tag),
				UniqueTag:       *tag,
				WaitClusterOpts: api.WaitClusterOpts{WaitForService: "ssh", WaitKind: "kubernetes"},
			}

			cluster, err := api.CreateAndWaitCluster(ctx, api.Methods, time.Minute, opts)
			if err != nil {
				return err
			}

			return InlineSsh(ctx, cluster.Cluster, sshOpts, args)
		}

		if *oneshot {
			if *container != "" {
				return fnerrors.BadInputError("--container_name is not compatible with --oneshot")
			}

			opts := api.CreateInstanceOpts{
				KeepAtExit: false,
				Purpose:    "Temporary instance for SSH",
				WaitClusterOpts: api.WaitClusterOpts{
					WaitForService: "ssh",
					WaitKind:       "kubernetes",
				},
				Duration: time.Minute,
			}

			cluster, err := api.CreateAndWaitCluster(ctx, api.Methods, *waitTimeout, opts)
			if err != nil {
				return err
			}

			return InlineSsh(ctx, cluster.Cluster, sshOpts, args)
		}

		cluster, args, err := SelectRunningCluster(ctx, args)
		if err != nil {
			if errors.Is(err, ErrEmptyClusterList) {
				PrintCreateClusterMsg(ctx)
				return nil
			}
			return err
		}

		if cluster == nil {
			return nil
		}

		return InlineSsh(ctx, cluster, sshOpts, args)
	})

	return cmd
}

func NewTopCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "top [instance-id]",
		Short: "Observe resource utilization of the target instance.",
		Args:  cobra.MaximumNArgs(1),
	}

	cmd.RunE = fncobra.RunE(func(ctx context.Context, args []string) error {
		cluster, _, err := SelectRunningCluster(ctx, args)
		if err != nil {
			if errors.Is(err, ErrEmptyClusterList) {
				PrintCreateClusterMsg(ctx)
				return nil
			}
			return err
		}

		if cluster == nil {
			return nil
		}

		return InlineSsh(ctx, cluster, InlineSshOpts{ForcePty: true}, []string{"/bin/sh", "-c", "command -v htop > /dev/null && htop || top"})
	})

	return cmd
}

type ConnectBits struct {
	Conn     net.Conn
	Signer   ssh.Signer
	Username string
}

type ConnectSshFunc func(context.Context, string) (ConnectBits, error)

func withSsh(ctx context.Context, connect ConnectSshFunc, user string, callback func(context.Context, *ssh.Client) error) error {
	bits, err := connect(ctx, user)
	if err != nil {
		return err
	}

	config := &ssh.ClientConfig{
		User: bits.Username,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(bits.Signer),
		},
		HostKeyCallback: ssh.HostKeyCallback(func(hostname string, remote net.Addr, key ssh.PublicKey) error { return nil }),
	}

	if bits.Signer.PublicKey().Type() == ssh.CertAlgoMLDSA44Ed25519 {
		config.HostKeyAlgorithms = []string{ssh.KeyAlgoMLDSA44Ed25519}
		config.KeyExchanges = []string{ssh.KeyExchangeMLKEM768X25519}
	}
	c, chans, reqs, err := ssh.NewClientConn(bits.Conn, bits.Conn.RemoteAddr().String(), config)
	if err != nil {
		return err
	}

	client := ssh.NewClient(c, chans, reqs)
	defer client.Close()

	return callback(ctx, client)
}

type InlineSshOpts struct {
	User            string
	ForwardSshAgent bool
	ForcePty        bool
	DisablePty      bool
	ContainerName   string
	Sidecar         string
}

func sidecarSigner(ctx context.Context, cluster *api.KubernetesCluster, sidecar string) (ssh.Signer, error) {
	key, err := ssh.GenerateCompositeKey(ssh.KeyAlgoMLDSA44Ed25519)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}

	req := api.SignSSHCertificateRequest{
		InstanceId: cluster.ClusterId,
		Sidecar:    sidecar,
		PublicKey:  string(ssh.MarshalAuthorizedKey(signer.PublicKey())),
	}
	var resp api.SignSSHCertificateResponse
	if err := api.Methods.SignSSHCertificate.Do(ctx, req, api.MaybeEndpoint(cluster.ApiEndpoint), fnapi.DecodeJSONResponse(&resp)); err != nil {
		return nil, err
	}

	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(resp.Certificate))
	if err != nil {
		return nil, fmt.Errorf("parsing SSH certificate: %w", err)
	}
	cert, ok := pub.(*ssh.Certificate)
	if !ok || cert.CertType != ssh.UserCert {
		return nil, errors.New("expected an SSH user certificate")
	}
	if cert.SignatureKey.Type() != ssh.KeyAlgoMLDSA44Ed25519 {
		return nil, errors.New("expected a hybrid ML-DSA-44/Ed25519 SSH certificate authority")
	}
	return ssh.NewCertSigner(cert, signer)
}

func InlineSsh(ctx context.Context, cluster *api.KubernetesCluster, opts InlineSshOpts, args []string) error {
	wantPty := !opts.DisablePty && ((len(args) == 0) || opts.ForcePty)

	hasLocalPty := false
	var localPty c.Console

	if wantPty && !isatty.IsTerminal(os.Stdin.Fd()) {
		fmt.Fprintln(console.Debug(ctx), "Pseudo-terminal will not be allocated because stdin is not a terminal.")
	}

	if wantPty {
		var err error
		localPty, err = c.ConsoleFromFile(os.Stdin)
		if err != nil {
			fmt.Printf("Could not get console from stdin: %v", err)
		} else {
			hasLocalPty = true
		}
	}

	connect := func(ctx context.Context, user string) (ConnectBits, error) {
		if opts.Sidecar != "" {
			token, err := fnapi.FetchToken(ctx)
			if err != nil {
				return ConnectBits{}, err
			}
			signer, err := sidecarSigner(fnapi.WithToken(ctx, token), cluster, opts.Sidecar)
			if err != nil {
				return ConnectBits{}, fmt.Errorf("obtaining SSH certificate for sidecar %q: %w", opts.Sidecar, err)
			}
			conn, err := api.DialHostedServiceWithToken(ctx, token, cluster, "ssh-sidecar", url.Values{"name": {opts.Sidecar}})
			if err != nil {
				return ConnectBits{}, fmt.Errorf("connecting to sidecar %q: %w", opts.Sidecar, err)
			}
			return ConnectBits{Conn: conn, Signer: signer, Username: "root"}, nil
		}

		sshSvc := api.ClusterService(cluster, "ssh")
		if sshSvc == nil || sshSvc.Endpoint == "" {
			return ConnectBits{}, fnerrors.Newf("instance does not have ssh")
		}

		if sshSvc.Status != "READY" {
			return ConnectBits{}, fnerrors.Newf("expected ssh to be READY, saw %q", sshSvc.Status)
		}

		signer, err := ssh.ParsePrivateKey(cluster.SshPrivateKey)
		if err != nil {
			return ConnectBits{}, err
		}

		peerConn, err := api.DialEndpoint(ctx, sshSvc.Endpoint)
		if err != nil {
			return ConnectBits{}, err
		}

		if user == "" {
			user = "root"
		}

		return ConnectBits{Conn: peerConn, Signer: signer, Username: user}, nil
	}

	if opts.ContainerName != "" {
		connect = func(ctx context.Context, user string) (ConnectBits, error) {
			if user != "" {
				return ConnectBits{}, fnerrors.BadInputError("--user and --container_name are exclusive")
			}

			token, err := fnapi.FetchToken(ctx)
			if err != nil {
				return ConnectBits{}, err
			}

			cli, err := compute.NewClient(ctx, token)
			if err != nil {
				return ConnectBits{}, err
			}

			defer cli.Close()

			sshc, err := cli.Compute.GetSSHConfig(ctx, &computev1beta.GetSSHConfigRequest{
				InstanceId:      cluster.ClusterId,
				TargetContainer: opts.ContainerName,
			})
			if err != nil {
				return ConnectBits{}, err
			}

			signer, err := ssh.ParsePrivateKey(sshc.SshPrivateKey)
			if err != nil {
				return ConnectBits{}, err
			}

			conn, err := net.Dial("tcp", sshc.Endpoint+":22")
			if err != nil {
				return ConnectBits{}, err
			}

			return ConnectBits{Conn: conn, Signer: signer, Username: sshc.Username}, nil
		}
	}

	err := withSsh(ctx, connect, opts.User, func(ctx context.Context, client *ssh.Client) error {
		session, err := client.NewSession()
		if err != nil {
			return err
		}

		if opts.ForwardSshAgent {
			if authSock := os.Getenv("SSH_AUTH_SOCK"); authSock != "" {
				if err := agent.ForwardToRemote(client, authSock); err != nil {
					return err
				}

				if err := agent.RequestAgentForwarding(session); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(console.Warnings(ctx), "ssh-agent forwarding requested, without a SSH_AUTH_SOCK\n")
			}
		}

		session.Stdin = os.Stdin
		session.Stdout = os.Stdout
		session.Stderr = os.Stderr

		defer session.Close()

		if hasLocalPty {
			done := con.EnterInputMode(ctx)
			defer done()

			if err := localPty.SetRaw(); err != nil {
				return err
			}

			defer localPty.Reset()

			w, h, err := term.GetSize(int(localPty.Fd()))
			if err != nil {
				return err
			}

			go listenForResize(ctx, localPty, session)

			if err := session.RequestPty("xterm", h, w, nil); err != nil {
				return err
			}
		}

		if len(args) > 0 {
			if err := session.Start(strings.Join(args, " ")); err != nil {
				return err
			}
		} else {
			if err := session.Shell(); err != nil {
				return err
			}
		}

		// Keep the instance alive while the shell or command runs.
		g := executor.New(ctx, "ssh")
		cancel := g.GoCancelable(func(ctx context.Context) error {
			return api.StartRefreshing(ctx, api.Methods, cluster, func(err error) error {
				if ctx.Err() != nil {
					return nil // The session ended while a refresh was in flight.
				}
				fmt.Fprintf(os.Stderr, "failed to refresh instance: %v\n", err)
				return nil
			})
		})
		g.Go(func(ctx context.Context) error {
			defer cancel()
			return session.Wait()
		})
		return g.Wait()
	})
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		// The SSH library also maps exit-signal to 128 + signal number.
		return fnerrors.ExitWithCode(err, exitErr.ExitStatus())
	}
	return err
}

func listenForResize(ctx context.Context, stdin c.Console, session *ssh.Session) {
	sig := make(chan os.Signal, 1)
	termios.NotifyWindowSize(sig)

	defer func() {
		signal.Stop(sig)
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case <-sig:
		}

		w, h, err := term.GetSize(int(stdin.Fd()))
		if err == nil {
			session.WindowChange(h, w)
		}
	}
}
