package main

import (
	"io"
	"os/exec"
	"sync"
	"time"
)

type processSpec struct {
	name   string
	args   []string
	dir    string
	env    []string
	stdout io.Writer
	stderr io.Writer
}

type managedProcess interface {
	Done() <-chan struct{}
	Err() error
	Stop(grace time.Duration) error
}

type managedProc struct {
	cmd      *exec.Cmd
	pid      int
	done     chan struct{}
	waitErr  error
	stopOnce sync.Once
	plat     platformHandle
}

func startManagedProcess(spec processSpec) (managedProcess, error) {
	cmd := exec.Command(spec.name, spec.args...)
	cmd.Dir = spec.dir
	if len(spec.env) > 0 {
		cmd.Env = spec.env
	}
	cmd.Stdout = spec.stdout
	cmd.Stderr = spec.stderr
	// Leave cmd.Stdin nil so child processes receive EOF/NUL instead of blocking
	// on interactive console prompts (such as cmd.exe "Terminate batch job (Y/N)?").

	plat, err := preparePlatformProcess(cmd)
	if err != nil {
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		plat.cleanup()
		return nil, err
	}

	p := &managedProc{
		cmd:  cmd,
		pid:  cmd.Process.Pid,
		done: make(chan struct{}),
		plat: plat,
	}
	p.plat.afterStart(cmd)

	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()

	return p, nil
}

func (p *managedProc) Done() <-chan struct{} {
	return p.done
}

func (p *managedProc) Err() error {
	<-p.done
	return p.waitErr
}

func (p *managedProc) Stop(grace time.Duration) error {
	p.stopOnce.Do(func() {
		select {
		case <-p.done:
			p.plat.cleanup()
			return
		default:
		}

		if grace > 0 && p.plat.interrupt(p.pid) == nil {
			timer := time.NewTimer(grace)
			select {
			case <-p.done:
				timer.Stop()
				p.plat.cleanup()
				return
			case <-timer.C:
			}
		}

		p.plat.forceKill(p.cmd, p.pid)
		<-p.done
		p.plat.cleanup()
	})
	return p.waitErr
}
