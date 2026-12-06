package etcd

import (
	"context"
	"errors"
	"testing"

	clientv3 "go.etcd.io/etcd/client/v3"
)

// grantInterleavingLease 只在真实 Grant 前插入受控交错，不替代 etcd 的 CAS 判定。
type grantInterleavingLease struct {
	clientv3.Lease
	beforeGrant func(context.Context) error
}

func (l *grantInterleavingLease) Grant(ctx context.Context, ttl int64) (*clientv3.LeaseGrantResponse, error) {
	if l.beforeGrant != nil {
		before := l.beforeGrant
		l.beforeGrant = nil
		if err := before(ctx); err != nil {
			return nil, err
		}
	}
	return l.Lease.Grant(ctx, ttl)
}

func TestRegistryRecoveryLeaseExpiryBetweenReadAndCommit(t *testing.T) {
	d := startLeaseDiscovery(t)
	options := registryOptions(t, d, "expiry-during-recovery")
	ready := true
	options.RegistrationReady = &ready
	r, err := NewRegistry(&options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Deregister() })
	if err := r.doRegister(); err != nil {
		t.Fatal(err)
	}
	before, oldLease := readRegistry(t, d, options)
	r.lease = &grantInterleavingLease{Lease: r.lease, beforeGrant: func(ctx context.Context) error {
		_, err := d.client.Revoke(ctx, clientv3.LeaseID(oldLease))
		return err
	}}

	// 租约到期删除旧键不是新代接管，必须保留现有恢复循环继续尝试的机会。
	if err := r.doRegister(); errors.Is(err, ErrRegistrationSuperseded) {
		t.Fatalf("expired own lease permanently fenced recovery: %v", err)
	} else if err != nil {
		if err := r.ctx.Err(); err != nil {
			t.Fatalf("retryable registration cancelled owner: %v", err)
		}
		if err := r.doRegister(); err != nil {
			t.Fatalf("retry after expired own lease: %v", err)
		}
	}
	after, newLease := readRegistry(t, d, options)
	if newLease == oldLease || after.Generation != before.Generation || after.Ready == nil || !*after.Ready {
		t.Fatalf("recovery changed identity or lost readiness: before=%+v after=%+v lease=%d/%d", before, after, oldLease, newLease)
	}
}

func TestRegistryRecoverySuccessorBetweenReadAndCommit(t *testing.T) {
	d := startLeaseDiscovery(t)
	options := registryOptions(t, d, "successor-during-recovery")
	old, err := NewRegistry(&options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Deregister() })
	if err := old.doRegister(); err != nil {
		t.Fatal(err)
	}
	next, err := NewRegistry(&options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Deregister() })
	old.lease = &grantInterleavingLease{Lease: old.lease, beforeGrant: func(context.Context) error {
		return next.doRegister()
	}}
	if err := old.doRegister(); !errors.Is(err, ErrRegistrationSuperseded) {
		t.Fatalf("successor must fence old recovery: %v", err)
	}
	info, _ := readRegistry(t, d, options)
	if info.Generation != next.generation {
		t.Fatalf("old recovery overwrote successor: %+v", info)
	}
}

func TestRegistryRecoveryCancellationBetweenReadAndCommit(t *testing.T) {
	d := startLeaseDiscovery(t)
	options := registryOptions(t, d, "cancel-during-recovery")
	r, err := NewRegistry(&options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Deregister() })
	if err := r.doRegister(); err != nil {
		t.Fatal(err)
	}
	_, oldLease := readRegistry(t, d, options)
	r.lease = &grantInterleavingLease{Lease: r.lease, beforeGrant: func(context.Context) error {
		r.cancel()
		return nil
	}}
	if err := r.doRegister(); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled owner unexpectedly recovered: %v", err)
	}
	_, unchangedLease := readRegistry(t, d, options)
	if unchangedLease != oldLease {
		t.Fatalf("cancelled recovery replaced old lease: %d/%d", oldLease, unchangedLease)
	}
}
