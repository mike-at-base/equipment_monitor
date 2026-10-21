package ingest

import (
	"net"
	"testing"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
)

// nullStore satisfies model.Store and counts step events, which is what the
// socket tests here assert on.
type nullStore struct{ steps int }

func (n *nullStore) AddStateInterval(model.StateInterval) {}
func (n *nullStore) AddStepEvent(model.StepEvent)         { n.steps++ }
func (n *nullStore) AddCycle(model.Cycle)                 {}
func (n *nullStore) AddModeInterval(model.ModeInterval)   {}
func (n *nullStore) AddOperatorEvent(model.OperatorEvent) {}
func (n *nullStore) AddDownEpisode(model.DownEpisode)     {}

func freePort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	c.Close()
	return p
}
