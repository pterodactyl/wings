package events

import (
	"testing"
	"time"

	. "github.com/franela/goblin"
)

func TestNewBus(t *testing.T) {
	g := Goblin(t)

	g.Describe("Events", func() {
		var bus *Bus
		g.BeforeEach(func() {
			bus = NewBus()
		})

		g.Describe("Publish", func() {
			const topic = "test"
			const message = "this is a test message!"

			g.It("publishes message to all listeners", func() {
				listener := make(chan []byte)
				listener2 := make(chan []byte)
				listener3 := make(chan []byte)
				bus.On(listener)
				bus.On(listener2)
				bus.On(listener3)
				defer bus.Off(listener)
				defer bus.Off(listener2)
				defer bus.Off(listener3)

				received := make(chan Event, 3)
				go func() {
					for i := 0; i < 3; i++ {
						select {
						case v := <-listener:
							received <- MustDecode(v)
						case v := <-listener2:
							received <- MustDecode(v)
						case v := <-listener3:
							received <- MustDecode(v)
						case <-time.After(1 * time.Second):
							return
						}
					}
				}()

				bus.Publish(topic, message)

				for i := 0; i < 3; i++ {
					select {
					case m := <-received:
						g.Assert(m.Topic).Equal(topic)
						g.Assert(m.Data).Equal(message)
					case <-time.After(1 * time.Second):
						g.Fail("all listeners did not receive the message in time")
					}
				}
			})
		})
	})
}
