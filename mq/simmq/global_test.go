package simmq

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Matkurban/server-tools/mq"
)

func TestName(t *testing.T) {
	const topic = "test"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var received atomic.Int64
	allReceived := make(chan struct{})
	var closeOnce sync.Once

	c := GetTopicConsumer(topic)
	go func() {
		fn := func(msg mq.Message) error {
			t.Logf("consumer key: %s, value: %s", msg.Key(), msg.Value())
			if received.Add(1) == 40 {
				closeOnce.Do(func() { close(allReceived) })
			}
			return nil
		}
		for {
			if err := c.Subscribe(ctx, fn); err != nil {
				return
			}
		}
	}()

	var wg sync.WaitGroup
	var count atomic.Int64
	for i := 0; i < 4; i++ {
		wg.Add(1)
		p := GetTopicProducer(topic)
		key := fmt.Sprintf("go_%d", i+1)

		go func() {
			defer wg.Done()
			for j := 1; j <= 10; j++ {
				value := fmt.Sprintf("value_%d", count.Add(1))
				if err := p.SendMessage(ctx, key, []byte(value)); err != nil {
					t.Errorf("send message err: %v", err)
					return
				}
			}
		}()
	}

	wg.Wait()
	<-allReceived
	cancel()
	_ = c.Close()
	_ = GetTopicProducer(topic).Close()
}
