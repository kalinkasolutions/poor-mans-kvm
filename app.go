package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// commandTimeout bounds every external command we shell out to. Both ddcutil
// and lsusb touch hardware and can block indefinitely.
const commandTimeout = 5 * time.Second

type App struct {
	config  Config
	ddcutil string
	lsusb   string
	udevadm string
}

func (a *App) watch() error {
	output, err := a.getUSBDevices()
	if err != nil {
		logMessage("Warning: could not get initial USB state: %v", err)
	}
	lastConnected := a.deviceConnected(output)

	cmd := exec.Command(a.udevadm, "monitor", "--udev", "--subsystem-match=usb")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "UDEV") {
			lastConnected = a.handleEvent(lastConnected)
		}
	}
	scanErr := scanner.Err()

	// Kill udevadm before waiting on it. If the loop stopped while udevadm is
	// still alive, nobody drains stdout and Wait blocks forever once the pipe
	// buffer fills, leaving the service alive but deaf to events.
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()

	// Reaching here always means we stopped watching, so always report an
	// error: the service is useless from now on and systemd must restart it.
	if scanErr != nil {
		return fmt.Errorf("reading udev events: %w", scanErr)
	}
	if waitErr != nil {
		return fmt.Errorf("udev monitor exited: %w", waitErr)
	}
	return errors.New("udev monitor exited unexpectedly")
}

func (a *App) handleEvent(lastConnected bool) bool {
	output, err := a.getUSBDevices()
	if err != nil {
		logMessage("Error getting USB devices: %v", err)
		return lastConnected
	}
	connected := a.deviceConnected(output)
	if connected != lastConnected {
		a.changeMonitorInput(connected)
	}
	return connected
}

func (a *App) deviceConnected(usbOutput string) bool {
	for _, line := range strings.Split(usbOutput, "\n") {
		if strings.Contains(line, a.config.DeviceID) {
			return true
		}
	}
	return false
}

func (a *App) getUSBDevices() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.lsusb)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (a *App) changeMonitorInput(connect bool) {
	var wg sync.WaitGroup
	for _, monitor := range a.config.Monitors {
		inputCode := monitor.ConnectInputCode
		if !connect {
			inputCode = monitor.DisconnectInputCode
		}
		logMessage("Switching monitor: %s to input: %s", monitor.DisplayBusNumber, inputCode)
		if a.config.ParallelMonitorSwitch {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runCommand(a.ddcutil, "--bus", monitor.DisplayBusNumber, "setvcp", monitor.VcpInputSourceCode, inputCode)
			}()
		} else {
			runCommand(a.ddcutil, "--bus", monitor.DisplayBusNumber, "setvcp", monitor.VcpInputSourceCode, inputCode)
		}
	}
	// Wait even in parallel mode: returning early lets the next event's ddcutil
	// calls overlap these on the same I2C bus, which corrupts DDC/CI writes.
	wg.Wait()
}

func runCommand(name string, arg ...string) {
	logMessage("executing: %s %s", name, strings.Join(arg, " "))
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, arg...)

	if output, err := cmd.CombinedOutput(); err != nil {
		logMessage("Failed to execute: %v", err.Error())
		logMessage("Error details: %s", string(output))
	}
}
