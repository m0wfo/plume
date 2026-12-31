package mongodb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/m0wfo/plume/internal/store"
)

// faultyConn closes instead of returning the next answer if lose is above 0. By
// then, the server has done what it was asked to.
type faultyConn struct {
	net.Conn
	lose *atomic.Int32
}

func (c faultyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err == nil && c.lose.Load() > 0 && c.lose.Add(-1) >= 0 {
		c.Close()
		return 0, errors.New("connection lost")
	}
	return n, err
}

type faultyDialer struct{ lose *atomic.Int32 }

func (d faultyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := new(net.Dialer).DialContext(ctx, network, address)
	return faultyConn{conn, d.lose}, err
}

// TestLostCommitReply checks that a change is never made twice if the connection
// breaks after the server has committed it.
func TestLostCommitReply(t *testing.T) {
	uri := os.Getenv("PLUME_TEST_DATABASE_URI")
	if uri == "" {
		t.Skip("PLUME_TEST_DATABASE_URI is not set")
	}
	ctx := t.Context()
	var commits, armed, lose atomic.Int32
	opts := options.Client().ApplyURI(uri).SetDialer(faultyDialer{&lose}).SetMonitor(&event.CommandMonitor{
		Started: func(_ context.Context, e *event.CommandStartedEvent) {
			if e.CommandName == "commitTransaction" {
				commits.Add(1)
				if armed.Load() > 0 {
					armed.Add(-1)
					lose.Store(1)
				}
			}
		},
	})
	// Background checks would use up the fault.
	opts.SetHeartbeatInterval(time.Hour).SetServerMonitoringMode("poll")
	prefix := fmt.Sprintf("plumetest%d", time.Now().UnixNano())
	client, err := connect(ctx, opts, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		names, _ := client.client.ListDatabaseNames(context.Background(), bson.D{})
		for _, name := range names {
			if strings.HasPrefix(name, prefix) {
				client.client.Database(name).Drop(context.Background())
			}
		}
		client.Close(context.Background())
	})
	db, err := client.Meta().Open(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}

	for lost := range int32(3) {
		before, err := db.Account(ctx)
		if err != nil {
			t.Fatal(err)
		}
		armed.Store(lost)
		runs := 0
		err = db.Update(ctx, func(tx store.MetaTx) error {
			runs++
			account, err := tx.Account(ctx)
			if err != nil {
				return err
			}
			account.ModSeq++
			return tx.PutAccount(ctx, account)
		})
		if n := commits.Swap(0); n != lost+1 {
			t.Errorf("lost %d replies: the driver sent %d commits", lost, n)
		}
		after, readErr := db.Account(ctx)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if err != nil || runs != 1 || after.ModSeq != before.ModSeq+1 {
			t.Errorf("lost %d replies: ran %d times, changed by %d, error %v", lost, runs, after.ModSeq-before.ModSeq, err)
		}
	}
}
