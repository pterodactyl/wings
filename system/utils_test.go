package system

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUtils(t *testing.T) {
	t.Run("ScanReader", func(t *testing.T) {
		prevMaxBufferSize := maxBufferSize
		t.Cleanup(func() { maxBufferSize = prevMaxBufferSize })

		t.Run("truncates and returns long lines", func(t *testing.T) {
			maxBufferSize = 10
			reader := strings.NewReader("hello world this is a long line\nof text that should be truncated\nnot here\nbut definitely on this line")

			var lines []string
			err := ScanReader(reader, func(line []byte) {
				lines = append(lines, string(line))
			})

			require.NoError(t, err)
			assert.Equal(t, []string{"hello worl", "of text th", "not here", "but defini"}, lines)
		})

		t.Run("replaces space-carriage-return sequences with CRLF", func(t *testing.T) {
			maxBufferSize = 64
			reader := strings.NewReader("foo \rbar\nbare\rcr\n")
			var lines []string
			err := ScanReader(reader, func(line []byte) {
				lines = append(lines, string(line))
			})

			require.NoError(t, err)
			assert.Equal(t, []string{"foo\r\nbar", "bare\rcr"}, lines)
		})
	})

	t.Run("AtomicBool", func(t *testing.T) {
		t.Run("SwapIf swaps value only when different", func(t *testing.T) {
			b := NewAtomicBool(false)

			assert.False(t, b.SwapIf(false))
			assert.False(t, b.Load())

			assert.True(t, b.SwapIf(true))
			assert.True(t, b.Load())

			assert.False(t, b.SwapIf(true))
			assert.True(t, b.Load())

			assert.True(t, b.SwapIf(false))
			assert.False(t, b.Load())
		})

		t.Run("marshals and unmarshals JSON", func(t *testing.T) {
			type testStruct struct {
				Value AtomicBool `json:"value"`
			}

			var o testStruct
			require.NoError(t, json.Unmarshal([]byte(`{"value":true}`), &o))
			assert.True(t, o.Value.Load())

			b, err := json.Marshal(&o)
			require.NoError(t, err)
			assert.Equal(t, []byte(`{"value":true}`), b)
		})
	})
}

func Benchmark_ScanReader(b *testing.B) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	var str string
	for i := 0; i < 10; i++ {
		str += strings.Repeat("hello \rworld", r.Intn(2000)) + "\n"
	}
	reader := strings.NewReader(str)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader.Reset(str)
		_ = ScanReader(reader, func(line []byte) {
			// no op
		})
	}
}
