package events

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestNewBus(t *testing.T) {
	t.Run("publishes message to all listeners", func(t *testing.T) {
		bus := NewBus()
		const topic = "test"
		const message = "this is a test message!"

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
				assert.Equal(t, topic, m.Topic)
				assert.Equal(t, message, m.Data)
			case <-time.After(1 * time.Second):
				t.Fatal("all listeners did not receive the message in time")
			}
		}
	})
}
