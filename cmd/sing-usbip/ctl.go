//go:build linux || (darwin && cgo) || windows

package main

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"time"

	E "github.com/sagernet/sing/common/exceptions"

	"github.com/spf13/cobra"
)

var ctlAddress string

var ctlCommand = &cobra.Command{
	Use:   "ctl COMMAND [ARG...]",
	Short: "Send one command to the passthrough policy of a running server",
	Long: "Send one command to the passthrough policy of a running server (run --policy)\n" +
		"and print the JSON reply. Commands: list; attach|detach BUSID;\n" +
		"rule BUSID always|never|none; allow BUSID on|off; default on|off|auto.",
	Args: cobra.MinimumNArgs(1),
	RunE: runCtl,
}

func init() {
	ctlCommand.Flags().StringVar(&ctlAddress, "to", "/run/xnu-usbip/control.sock", "control socket path, or host:port")
	mainCommand.AddCommand(ctlCommand)
}

func runCtl(_ *cobra.Command, args []string) error {
	network := "unix"
	if !strings.Contains(ctlAddress, "/") {
		network = "tcp"
	}
	conn, err := net.DialTimeout(network, ctlAddress, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	_, err = fmt.Fprintln(conn, strings.Join(args, " "))
	if err != nil {
		return err
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return E.Cause(err, "read reply")
	}
	fmt.Print(reply)
	if strings.HasPrefix(reply, `{"ok":false`) {
		return E.New("command failed")
	}
	return nil
}
