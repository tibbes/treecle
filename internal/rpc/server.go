package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/outline"
	"github.com/tibbes/treecle/internal/pb"
)

// DefaultSocket returns the default socket path: $TREECLE_SOCKET if set
// (as it is for actions), else a per-user location.
func DefaultSocket() string {
	if s := os.Getenv("TREECLE_SOCKET"); s != "" {
		return s
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "treecle.sock")
	}
	d, err := os.UserCacheDir()
	if err != nil {
		d = os.TempDir()
	}
	return filepath.Join(d, "treecle", "treecle.sock")
}

// Protocol is the version of the protocol spoken by this build; clients
// refuse to talk to a server with a different one.
const Protocol = 2

type server struct {
	pb.UnimplementedTreecleServer
	lib *library.Library
	ru  *actions.Runner
}

// NewServer returns a gRPC server serving the documents in lib and running
// actions with ru.
func NewServer(lib *library.Library, ru *actions.Runner) *grpc.Server {
	g := grpc.NewServer()
	pb.RegisterTreecleServer(g, &server{lib: lib, ru: ru})
	return g
}

// Listen creates the Unix socket at path, refusing if another server is
// already running there and removing a stale socket otherwise. The socket
// is only accessible to the current user. A lock file next to the socket
// stops two servers starting at once; it is held until the listener is
// closed.
func Listen(path string) (net.Listener, error) {
	// sun_path is 104 bytes on macOS/BSD and 108 on Linux, including the NUL.
	if len(path) > 103 {
		return nil, fmt.Errorf("socket path is too long for a Unix socket (%d bytes, max 103): %s", len(path), path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("a server is already running on %s", path)
	}
	fail := func(err error) (net.Listener, error) {
		lock.Close()
		return nil, err
	}
	if listening(path) {
		return fail(fmt.Errorf("a server is already listening on %s", path))
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return fail(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return fail(err)
	}
	return &lockedListener{Listener: l, lock: lock}, nil
}

type lockedListener struct {
	net.Listener
	lock *os.File
	once sync.Once
}

func (l *lockedListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { l.lock.Close() })
	return err
}

func listening(path string) bool {
	c, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		c.Close()
	}
	return err == nil
}

// Dial connects to the server at the Unix socket path. If no server is
// running and start is not nil, Dial calls start to start one and waits
// for it.
func Dial(path string, start func() error) (pb.TreecleClient, func() error, error) {
	if !listening(path) {
		if start == nil {
			return nil, nil, fmt.Errorf("no treecle server at %s (start one with `treecle serve`)", path)
		}
		if err := start(); err != nil {
			return nil, nil, fmt.Errorf("starting a treecle server: %w", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for !listening(path) {
			if time.Now().After(deadline) {
				return nil, nil, fmt.Errorf("started a treecle server, but it is not listening on %s (see serve.log next to it)", path)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	conn, err := grpc.NewClient("unix:"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, err
	}
	c := pb.NewTreecleClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := c.Info(ctx, &pb.InfoRequest{})
	if status.Code(err) == codes.Unimplemented || err == nil && info.Protocol != Protocol {
		conn.Close()
		return nil, nil, fmt.Errorf("the treecle server on %s is a different version; stop it (e.g. pkill -f 'treecle serve') and try again", path)
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	return c, conn.Close, nil
}

func toStatus(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, library.ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, library.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, library.ErrChanged):
		return status.Error(codes.Aborted, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// use calls f with the request's document.
func (s *server) use(document string, f func(*library.Document) error) error {
	return toStatus(s.lib.Use(document, f))
}

func optInt(p *int32) int {
	if p == nil {
		return -1
	}
	return int(*p)
}

func (s *server) Info(context.Context, *pb.InfoRequest) (*pb.InfoResponse, error) {
	return &pb.InfoResponse{Protocol: Protocol}, nil
}

func (s *server) Get(_ context.Context, req *pb.GetRequest) (resp *pb.GetResponse, err error) {
	return resp, s.use(req.Document, func(d *library.Document) error {
		n, path, v, err := d.Get(req.Id, optInt(req.Depth))
		if err != nil {
			return err
		}
		resp = &pb.GetResponse{Node: ToPB(n), Path: pathToPB(path), Version: v}
		return nil
	})
}

func (s *server) GetMarkdown(_ context.Context, req *pb.GetRequest) (resp *pb.GetMarkdownResponse, err error) {
	return resp, s.use(req.Document, func(d *library.Document) error {
		md, path, err := d.Markdown(req.Id, optInt(req.Depth))
		resp = &pb.GetMarkdownResponse{Markdown: md, Path: pathToPB(path)}
		return err
	})
}

func (s *server) Insert(_ context.Context, req *pb.InsertRequest) (resp *pb.InsertResponse, err error) {
	return resp, s.use(req.Document, func(d *library.Document) error {
		var ids []string
		var err error
		switch c := req.Content.(type) {
		case *pb.InsertRequest_Markdown:
			ids, err = d.InsertMarkdown(req.ParentId, optInt(req.Index), c.Markdown)
		case *pb.InsertRequest_Nodes:
			nodes := make([]*outline.Node, len(c.Nodes.GetNodes()))
			for i, n := range c.Nodes.GetNodes() {
				nodes[i] = FromPB(n)
			}
			ids, err = d.Insert(req.ParentId, optInt(req.Index), nodes)
		default:
			return fmt.Errorf("%w: no content", library.ErrInvalid)
		}
		resp = &pb.InsertResponse{Ids: ids}
		return err
	})
}

func (s *server) Replace(_ context.Context, req *pb.ReplaceRequest) (resp *pb.ReplaceResponse, err error) {
	return resp, s.use(req.Document, func(d *library.Document) error {
		r, err := d.Replace(req.Id, req.Markdown)
		resp = &pb.ReplaceResponse{Created: int32(r.Created), Updated: int32(r.Updated), Deleted: int32(r.Deleted)}
		return err
	})
}

func (s *server) Update(_ context.Context, req *pb.UpdateRequest) (*pb.UpdateResponse, error) {
	return &pb.UpdateResponse{}, s.use(req.Document, func(d *library.Document) error {
		return d.Update(req.Id, req.Title, req.Body)
	})
}

func (s *server) Delete(_ context.Context, req *pb.DeleteRequest) (*pb.DeleteResponse, error) {
	return &pb.DeleteResponse{}, s.use(req.Document, func(d *library.Document) error {
		return d.Delete(req.Id)
	})
}

func (s *server) Move(_ context.Context, req *pb.MoveRequest) (*pb.MoveResponse, error) {
	return &pb.MoveResponse{}, s.use(req.Document, func(d *library.Document) error {
		return d.Move(req.Id, req.NewParentId, optInt(req.Index))
	})
}

func (s *server) Search(_ context.Context, req *pb.SearchRequest) (resp *pb.SearchResponse, err error) {
	resp = &pb.SearchResponse{}
	return resp, s.use(req.Document, func(d *library.Document) error {
		results, err := d.Search(req.Query, int(req.Limit))
		for _, r := range results {
			resp.Results = append(resp.Results, &pb.SearchResult{Id: r.ID, Title: r.Title, Path: pathToPB(r.Path)})
		}
		return err
	})
}

// Watch keeps the document open while the stream lasts.
func (s *server) Watch(req *pb.WatchRequest, stream grpc.ServerStreamingServer[pb.WatchEvent]) error {
	d, release, err := s.lib.Open(req.Document)
	if err != nil {
		return toStatus(err)
	}
	defer release()
	ch, cancel := d.Subscribe()
	defer cancel()
	runs, cancelRuns := s.ru.Subscribe()
	defer cancelRuns()
	if err := stream.Send(&pb.WatchEvent{Version: d.Version()}); err != nil {
		return err
	}
	for {
		var v uint64
		select {
		case <-stream.Context().Done():
			return nil
		case v = <-ch:
		case <-runs:
			v = d.Version()
		}
		if err := stream.Send(&pb.WatchEvent{Version: v}); err != nil {
			return err
		}
	}
}

func (s *server) ListActions(context.Context, *pb.ListActionsRequest) (*pb.ListActionsResponse, error) {
	names, err := s.ru.Actions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.ListActionsResponse{Names: names, Dir: s.ru.Dir()}, nil
}

// StartRun keeps the document open until the run finishes.
func (s *server) StartRun(_ context.Context, req *pb.StartRunRequest) (*pb.Run, error) {
	if req.NodeId == library.RootID {
		return nil, status.Error(codes.InvalidArgument, "actions run on a node, not the root")
	}
	d, release, err := s.lib.Open(req.Document)
	if err != nil {
		return nil, toStatus(err)
	}
	if _, _, _, err := d.Get(req.NodeId, 0); err != nil {
		release()
		return nil, toStatus(err)
	}
	r, err := s.ru.Start(req.Action, d.Path(), req.NodeId, release)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return RunToPB(r), nil
}

func (s *server) CancelRun(_ context.Context, req *pb.CancelRunRequest) (*pb.CancelRunResponse, error) {
	if err := s.ru.Cancel(req.Id); err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	return &pb.CancelRunResponse{}, nil
}

func (s *server) ListRuns(_ context.Context, req *pb.ListRunsRequest) (*pb.ListRunsResponse, error) {
	doc, err := library.Canonical(req.Document)
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &pb.ListRunsResponse{}
	for _, r := range s.ru.Runs() {
		if r.Document == doc {
			resp.Runs = append(resp.Runs, RunToPB(r))
		}
	}
	return resp, nil
}

// ActionInput returns the stdin for an action on a node: the node's
// ancestor path followed by its subtree as Markdown.
func ActionInput(lib *library.Library) func(document, nodeID string) (string, error) {
	return func(document, nodeID string) (in string, err error) {
		return in, lib.Use(document, func(d *library.Document) error {
			md, path, err := d.Markdown(nodeID, -1)
			in = "Path: " + FormatPath(path) + "\n\n" + md
			return err
		})
	}
}
