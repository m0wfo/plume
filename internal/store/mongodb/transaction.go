package mongodb

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// errNothingToCommit makes transact roll back, and succeed.
var errNothingToCommit = errors.New("nothing to commit")

// transact runs fn in a transaction. fn must use the context it is given, and may
// run several times. The driver's own WithTransaction doesn't work here, because
// DocumentDB reports conflicts without the label that it looks for.
func transact(ctx context.Context, client *mongo.Client, fn func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	session, err := client.StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(context.WithoutCancel(ctx))

	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 200*time.Millisecond) {
		retry, err := attempt(ctx, session, fn)
		if !retry {
			return err
		}
		select {
		case <-time.After(rand.N(wait)):
		case <-ctx.Done():
			return fmt.Errorf("gave up on a transaction: %w", err)
		}
	}
}

// attempt runs fn once. If retry is set, nothing was changed.
func attempt(ctx context.Context, session *mongo.Session, fn func(ctx context.Context) error) (retry bool, err error) {
	if err := session.StartTransaction(); err != nil {
		return false, err
	}
	if err := fn(mongo.NewSessionContext(ctx, session)); err != nil {
		// Also if ctx is done, because the transaction keeps others waiting.
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = session.AbortTransaction(abortCtx)
		if errors.Is(err, errNothingToCommit) {
			return false, nil
		}
		return isConflict(err) || hasLabel(err, "TransientTransactionError"), err
	}
	err = session.CommitTransaction(ctx)
	if err == nil || isConflict(err) {
		return err != nil, err
	}
	// The driver has already sent the commit again if the connection broke. Any
	// other error can mean that it had worked the first time, so running fn again
	// could make the change twice.
	return false, fmt.Errorf("can't tell if a change was saved: %w", err)
}

func isConflict(err error) bool { return hasCode(err, codeWriteConflict) }

func hasLabel(err error, label string) bool {
	var labeled mongo.LabeledError
	return errors.As(err, &labeled) && labeled.HasErrorLabel(label)
}

// find returns the documents that match a filter.
func find[T any](ctx context.Context, c *mongo.Collection, filter bson.D, opts ...options.Lister[options.FindOptions]) ([]T, error) {
	cursor, err := c.Find(ctx, filter, opts...)
	if err != nil {
		return nil, err
	}
	var docs []T
	err = cursor.All(ctx, &docs)
	return docs, err
}
