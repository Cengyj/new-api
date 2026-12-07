package service

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"time"
)

// RunBackupCoordinationCLI retires an explicitly stopped/isolated process.
// Acquiring the executor's volume lock requires stopping the executor too;
// a heartbeat timeout is never accepted as evidence of retirement.
func RunBackupCoordinationCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "retire-node" {
		_, _ = fmt.Fprintln(stderr, "Usage: new-api backup retire-node (--node-id ID | --gateway-node NAME) --confirm-stopped")
		return 2
	}
	flags := flag.NewFlagSet("backup retire-node", flag.ContinueOnError)
	flags.SetOutput(stderr)
	nodeID := flags.String("node-id", "", "registered backup node ID")
	gateway := flags.String("gateway-node", "", "historical gateway NODE_NAME")
	confirmed := flags.Bool("confirm-stopped", false, "confirm this node was stopped and isolated from the database")
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if !*confirmed || (*nodeID == "") == (*gateway == "") || flags.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "Stop and isolate the retired node first, then select exactly one node ID or historical gateway name and pass --confirm-stopped")
		return 2
	}
	dir := os.Getenv("DATABASE_BACKUP_DIR")
	if dir == "" {
		dir = "backups"
	}
	coordination := filepath.Join(dir, "coordination")
	if _, err := os.Stat(filepath.Join(coordination, "members.json")); err != nil {
		_, _ = fmt.Fprintln(stderr, "The executor membership store is unavailable")
		return 1
	}
	lifecycle, err := NewDatabaseRestoreLifecycle(coordination)
	if err == nil {
		defer lifecycle.Close()
		err = lifecycle.retireNode(*nodeID, *gateway)
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "Node retirement was persisted. Its old persistent identity cannot rejoin. Restart the executor; re-enrollment requires a new node ID and a new private coordination volume.")
	return 0
}

func (lifecycle *DatabaseRestoreLifecycle) retireNode(nodeID, gateway string) error {
	lifecycle.mu.Lock()
	defer lifecycle.mu.Unlock()
	if !lifecycle.IsExecutor() {
		return errors.New("run node retirement on the stopped backup executor")
	}
	if lifecycle.cluster.Phase != "open" {
		return errors.New("nodes cannot be retired during an unfinished restoration")
	}
	next := lifecycle.cluster
	next.Members = maps.Clone(next.Members)
	next.RetiredStorage = maps.Clone(next.RetiredStorage)
	next.RetiredGateways = maps.Clone(next.RetiredGateways)
	if nodeID != "" {
		if nodeID == lifecycle.local.NodeID {
			return errors.New("the fixed backup executor cannot retire itself")
		}
		member, ok := next.Members[nodeID]
		if !ok {
			return errors.New("the selected backup node is not registered")
		}
		next.RetiredStorage[member.StorageID] = true
		gateway = member.GatewayNode
		delete(next.Members, nodeID)
	} else {
		for _, member := range next.Members {
			if member.GatewayNode == gateway {
				return errors.New("this gateway is registered; retire it by --node-id instead")
			}
		}
	}
	if gateway != "" {
		next.RetiredGateways[gateway] = time.Now().Unix()
	}
	return lifecycle.commitClusterLocked(next)
}
