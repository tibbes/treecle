package rpc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/outline"
	"github.com/tibbes/treecle/internal/pb"
)

var seeds = []string{
	"",
	"pre\n# a {#x +3}\n## b\nbody\n```\n# c\n```\n",
	"# {} {}\n#### deep\n# é {#z9}",
}

// Markdown -> outline -> protobuf (wire) -> outline must be lossless.
func FuzzOutlineToPB(f *testing.F) {
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, md string) {
		n := outline.Parse(md)
		wire, err := proto.Marshal(ToPB(n))
		if err != nil {
			t.Fatal(err)
		}
		var p pb.Node
		if err := proto.Unmarshal(wire, &p); err != nil {
			t.Fatal(err)
		}
		if back := FromPB(&p); !outline.Equal(back, n) {
			t.Fatalf("outline -> pb -> outline changed the tree for %q", md)
		}
	})
}

// Any decodable protobuf node must survive pb -> outline -> pb.
func FuzzPBToOutline(f *testing.F) {
	for _, s := range seeds {
		b, _ := proto.Marshal(ToPB(outline.Parse(s)))
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, wire []byte) {
		// Unknown fields are not represented in the outline model.
		var p pb.Node
		if (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(wire, &p) != nil {
			return
		}
		if back := ToPB(FromPB(&p)); !proto.Equal(back, &p) {
			t.Fatalf("pb -> outline -> pb changed the node")
		}
	})
}

func TestEndToEnd(t *testing.T) {
	dir, err := os.MkdirTemp("", "tc") // short path: Unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	dir, _ = filepath.EvalSymlinks(dir)
	sock := filepath.Join(dir, "s.sock")
	docA, docB := filepath.Join(dir, "a.md"), filepath.Join(dir, "b.md")

	// Dial starts a server when there is none.
	lib := library.New()
	started := 0
	start := func() error {
		started++
		l, err := Listen(sock)
		if err != nil {
			return err
		}
		g := NewServer(lib, actions.NewRunner(dir, nil, nil))
		go g.Serve(l)
		t.Cleanup(g.Stop)
		return nil
	}
	c, closeFn, err := Dial(sock, start)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if _, close2, err := Dial(sock, start); err != nil || started != 1 {
		t.Fatalf("second Dial: started %d servers, %v", started, err)
	} else {
		close2()
	}
	if _, err := Listen(sock); err == nil {
		t.Error("second Listen succeeded")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	watchCtx, stopWatch := context.WithCancel(ctx)
	watch, err := c.Watch(watchCtx, &pb.WatchRequest{Document: docA})
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := watch.Recv(); err != nil || ev.Version != 0 {
		t.Fatalf("first watch event = %v, %v", ev, err)
	}

	ins, err := c.Insert(ctx, &pb.InsertRequest{Document: docA, Content: &pb.InsertRequest_Markdown{Markdown: "# Q\n## A"}})
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := watch.Recv(); err != nil || ev.Version != 1 {
		t.Fatalf("watch event = %v, %v", ev, err)
	}
	_, err = c.Insert(ctx, &pb.InsertRequest{Document: docA, ParentId: ins.Ids[0], Index: proto.Int32(0),
		Content: &pb.InsertRequest_Nodes{Nodes: &pb.Nodes{Nodes: []*pb.Node{{Title: "First", Body: "# esc"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, &pb.GetRequest{Document: docA, Id: ins.Ids[0], Depth: proto.Int32(0)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Node.Title != "Q" || got.Node.HiddenChildren != 2 {
		t.Errorf("Get = %v", got.Node)
	}
	full, err := c.Get(ctx, &pb.GetRequest{Document: docA})
	if err != nil {
		t.Fatal(err)
	}
	if b := full.Node.Children[0].Children[0].Body; b != `\# esc` {
		t.Errorf("body not normalised: %q", b)
	}

	_, err = c.Delete(ctx, &pb.DeleteRequest{Document: docA, Id: "nope"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("Delete unknown: %v", err)
	}
	_, err = c.Replace(ctx, &pb.ReplaceRequest{Document: docA, Id: ins.Ids[0], Markdown: "# a\n# b"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad Replace: %v", err)
	}
	// Another document is separate, and is not kept open by one-off calls.
	if _, err := c.Insert(ctx, &pb.InsertRequest{Document: docB, Content: &pb.InsertRequest_Markdown{Markdown: "# Other"}}); err != nil {
		t.Fatal(err)
	}
	if b, err := c.GetMarkdown(ctx, &pb.GetRequest{Document: docB}); err != nil || !strings.HasPrefix(b.Markdown, "# Other {#") {
		t.Errorf("b = %v, %v", b, err)
	}
	if paths := lib.Paths(); len(paths) != 1 || paths[0] != docA {
		t.Errorf("open documents = %v, want just a.md (held by the watch)", paths)
	}
	stopWatch()
	for deadline := time.Now().Add(5 * time.Second); len(lib.Paths()) > 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("a.md still open after its watch ended: %v", lib.Paths())
		}
	}
	if data, _ := os.ReadFile(docA); !strings.HasPrefix(string(data), "# Q\n") {
		t.Errorf("a.md = %q", data)
	}

	_, err = c.Get(ctx, &pb.GetRequest{Document: "relative.md"})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("relative document: %v", err)
	}
}

// oldServer implements only the original protocol.
type oldServer struct{ pb.UnimplementedTreecleServer }

func TestDialRefusesOtherVersions(t *testing.T) {
	dir, err := os.MkdirTemp("", "tc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s.sock")
	l, err := Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	g := grpc.NewServer()
	pb.RegisterTreecleServer(g, oldServer{})
	go g.Serve(l)
	defer g.Stop()
	if _, _, err := Dial(sock, nil); err == nil || !strings.Contains(err.Error(), "different version") {
		t.Errorf("Dial = %v", err)
	}
}
