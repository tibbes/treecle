// Package cli defines the treecle command line.
package cli

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/mcpserver"
	"github.com/tibbes/treecle/internal/pb"
	"github.com/tibbes/treecle/internal/rpc"
	"github.com/tibbes/treecle/internal/tui"
)

const version = "0.1.0-dev"

// Execute runs the command line.
func Execute() error {
	var socket, file string

	withClient := func(f func(c pb.TreecleClient) error) error {
		sock, err := filepath.Abs(socket)
		if err != nil {
			return err
		}
		c, closeFn, err := rpc.Dial(sock, func() error { return startServer(sock) })
		if err != nil {
			return err
		}
		defer closeFn()
		return f(c)
	}
	document := func() (string, error) { return filepath.Abs(file) }

	root := &cobra.Command{
		Use:   "treecle [file]",
		Short: "A shared outliner for people and AI agents",
		Long: "treecle opens an outline file (default treecle.md) in the terminal outliner.\n\n" +
			"All commands talk to a treecle server, starting one if none is running.",
		Version:       version,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				file = args[0]
			}
			doc, err := document()
			if err != nil {
				return err
			}
			return withClient(func(c pb.TreecleClient) error { return tui.Run(c, doc) })
		},
	}
	root.PersistentFlags().StringVar(&socket, "socket", rpc.DefaultSocket(), "Unix socket of the treecle server")
	defaultFile := os.Getenv("TREECLE_DOCUMENT") // set for actions
	if defaultFile == "" {
		defaultFile = "treecle.md"
	}
	root.PersistentFlags().StringVarP(&file, "file", "f", defaultFile, "outline file (default $TREECLE_DOCUMENT, else treecle.md)")

	var actionsDir string
	serve := &cobra.Command{
		Use:   "serve",
		Short: "Run a treecle server (clients start one automatically if needed)",
		Long: "Run a treecle server on the Unix socket. It opens outline files as clients ask for them,\n" +
			"and drops each from memory when no client is using it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sock, err := filepath.Abs(socket)
			if err != nil {
				return err
			}
			self, err := os.Executable()
			if err != nil {
				return err
			}
			env, err := actions.BaseEnv()
			if err != nil {
				return err
			}
			lib := library.New()
			runner := actions.NewRunner(actionsDir,
				append(env, "TREECLE="+self, "TREECLE_SOCKET="+sock), rpc.ActionInput(lib))
			defer runner.Shutdown()
			l, err := rpc.Listen(sock)
			if err != nil {
				return err
			}
			defer os.Remove(sock)
			g := rpc.NewServer(lib, runner)
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			go func() {
				<-ctx.Done()
				g.Stop()
			}()
			log.Printf("serving on %s (actions from %s)", sock, actionsDir)
			return g.Serve(l)
		},
	}
	serve.Flags().StringVar(&actionsDir, "actions", defaultActionsDir(), "directory of action executables")

	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run an MCP server on stdin/stdout for AI agents",
		Long: "Run an MCP server on stdin/stdout, giving AI agents access to the outline (.md) files in the\n" +
			"current directory and below.\n\n" +
			"For example, with Claude Code:\n\n  claude mcp add treecle -- treecle mcp",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(func(c pb.TreecleClient) error {
				s, err := mcpserver.New(c, version, ".")
				if err != nil {
					return err
				}
				return s.Run(cmd.Context(), &mcp.StdioTransport{})
			})
		},
	}

	var depth int32
	cat := &cobra.Command{
		Use:   "cat [node-id]",
		Short: "Print the outline, or a subtree, as Markdown",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := document()
			if err != nil {
				return err
			}
			req := &pb.GetRequest{Document: doc}
			if len(args) == 1 {
				req.Id = args[0]
			}
			if depth >= 0 {
				req.Depth = proto.Int32(depth)
			}
			return withClient(func(c pb.TreecleClient) error {
				r, err := c.GetMarkdown(cmd.Context(), req)
				if err != nil {
					return err
				}
				_, err = io.WriteString(cmd.OutOrStdout(), r.Markdown)
				return err
			})
		},
	}
	cat.Flags().Int32VarP(&depth, "depth", "d", -1, "levels of descendants to show (-1 for all)")

	insert := &cobra.Command{
		Use:   "insert [parent-id]",
		Short: "Insert Markdown from stdin under a node (default: the top level)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			md, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return err
			}
			doc, err := document()
			if err != nil {
				return err
			}
			req := &pb.InsertRequest{Document: doc, Content: &pb.InsertRequest_Markdown{Markdown: string(md)}}
			if len(args) == 1 {
				req.ParentId = args[0]
			}
			return withClient(func(c pb.TreecleClient) error {
				r, err := c.Insert(cmd.Context(), req)
				if err != nil {
					return err
				}
				for _, id := range r.Ids {
					fmt.Fprintln(cmd.OutOrStdout(), id)
				}
				return nil
			})
		},
	}

	run := &cobra.Command{
		Use:   "run [action node-id]",
		Short: "Run an action on a node, or list the available actions",
		Args: cobra.MatchAll(cobra.MaximumNArgs(2), func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return fmt.Errorf("need both an action and a node id")
			}
			return nil
		}),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withClient(func(c pb.TreecleClient) error {
				if len(args) == 0 {
					r, err := c.ListActions(cmd.Context(), &pb.ListActionsRequest{})
					if err != nil {
						return err
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "actions in %s:\n", r.Dir)
					for _, n := range r.Names {
						fmt.Fprintln(cmd.OutOrStdout(), n)
					}
					return nil
				}
				doc, err := document()
				if err != nil {
					return err
				}
				r, err := c.StartRun(cmd.Context(), &pb.StartRunRequest{Document: doc, Action: args[0], NodeId: args[1]})
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "started run %d\n", r.Id)
				return nil
			})
		},
	}

	root.AddCommand(serve, mcpCmd, cat, insert, run)
	return root.ExecuteContext(context.Background())
}

// defaultActionsDir is ~/.config/treecle/actions, with the home directory
// from the user database rather than the environment.
func defaultActionsDir() string {
	u, err := user.Current()
	if err != nil {
		return "actions"
	}
	return filepath.Join(u.HomeDir, ".config", "treecle", "actions")
}

// startServer starts `treecle serve` on socket in the background. So that
// a server behaves the same whoever starts it, it runs in its own session
// from the root directory, with only the fixed base environment and the
// default actions directory. Its output goes to serve.log beside the
// socket.
func startServer(socket string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	env, err := actions.BaseEnv()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(filepath.Join(filepath.Dir(socket), "serve.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logf.Close()
	cmd := exec.Command(self, "serve", "--socket", socket)
	cmd.Dir = "/"
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait() // reap it if it exits while this client is running
	return nil
}
