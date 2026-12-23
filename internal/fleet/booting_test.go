package fleet

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"golang.org/x/crypto/ssh"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
	"gitlab.com/gitlab-org/fleeting/taskscaler"
)

// dockerSSH is a VM's SSH server whose sessions answer readyScript, or never
// end while cloud-init is said to be running.
type dockerSSH struct {
	addr     string
	booting  atomic.Bool
	sessions atomic.Int32
}

func newDockerSSH(t *testing.T) *dockerSSH {
	t.Helper()
	_, key, _ := ed25519.GenerateKey(nil)
	signer, _ := ssh.NewSignerFromKey(key)
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	v := &dockerSSH{addr: ln.Addr().String()}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go v.serve(c, cfg)
		}
	}()
	return v
}

func (v *dockerSSH) serve(c net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				_ = r.Reply(r.Type == "exec", nil)
				if r.Type != "exec" {
					continue
				}
				v.sessions.Add(1)
				if v.booting.Load() {
					continue
				}
				_, _ = ch.Write([]byte("28.0.0\n"))
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				ch.Close()
			}
		}()
	}
}

// unreachable is a plugin whose instances have no address until reach.
type unreachable struct {
	*reachable
	up    atomic.Bool
	asked atomic.Int32
}

func (u *unreachable) ConnectInfo(ctx context.Context, id string) (provider.ConnectInfo, error) {
	u.asked.Add(1)
	if !u.up.Load() {
		return provider.ConnectInfo{}, errors.New("no address yet")
	}
	return u.reachable.ConnectInfo(ctx, id)
}

// gitlab-runner gives a shutdown 30 seconds. A VM that is still booting must
// not use them up: none of the class's VMs would be removed.
func TestShutdownDoesNotWaitForABootingVM(t *testing.T) {
	vm := newDockerSSH(t)
	vm.booting.Store(true)
	group := newReachable(t, vm.addr)
	down, stop := context.WithCancel(context.Background())
	defer stop()
	log := hclog.NewNullLogger()
	ts, err := taskscaler.New(context.Background(), initialised{group, provider.ProviderInfo{ID: "cloud", MaxSize: 10}},
		append(scalerOptions(Class{MaxInstances: 2}, provider.Settings{}, dockerReady(down, group, false, nil, log), nil, log),
			taskscaler.WithUpdateInterval(50*time.Millisecond),
			taskscaler.WithUpdateIntervalWhenExpecting(50*time.Millisecond),
			taskscaler.WithShutdownDeletionInterval(10*time.Millisecond))...)
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.ConfigureSchedule(taskscaler.Schedule{IdleCount: 1, IdleTime: time.Hour}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no VM's setup was waited for", func() bool { return vm.sessions.Load() > 0 })

	stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ts.Shutdown(ctx)
	if ctx.Err() != nil {
		t.Error("the shutdown waited for the booting VM")
	}
	group.mu.Lock()
	defer group.mu.Unlock()
	if len(group.instances) > 0 {
		t.Errorf("left behind: %v", group.instances)
	}
}

func TestShutdownGivesUpOnAVMWithoutAnAddress(t *testing.T) {
	group := &unreachable{reachable: newReachable(t, "")}
	down, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- dockerUp(down, group, false, nil, hclog.NewNullLogger())(nil, taskscaler.UpFuncInstance{ID: "i-1"})
	}()
	eventually(t, "the VM was not looked at", func() bool { return group.asked.Load() > 0 })
	stop()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a VM that never answered was admitted")
		}
	case <-time.After(5 * time.Second):
		t.Error("the VM is still waited for")
	}
}

// Giving up on a VM restored with a job would release the job, which the
// next fleetci is to follow.
func TestShutdownStillWaitsForAVMWithAJob(t *testing.T) {
	vm := newDockerSSH(t)
	group := &unreachable{reachable: newReachable(t, vm.addr)}
	down, stop := context.WithCancel(context.Background())
	stop()
	done := make(chan error, 1)
	go func() {
		done <- dockerUp(down, group, false, nil, hclog.NewNullLogger())(nil,
			taskscaler.UpFuncInstance{ID: "i-1", Restored: true, Acquisitions: []string{"job"}})
	}()
	eventually(t, "the VM was looked at once only", func() bool { return group.asked.Load() > 1 })
	group.up.Store(true)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the job's VM was given up on: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the VM never became ready")
	}
}
