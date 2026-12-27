package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"
)

func TestLateCommitFailureWindow(t *testing.T) {
	var stats traceStats
	h := bytes.Repeat([]byte{87}, 32)
	args := append([]byte{0, 0, 0, 32}, h...)
	for i := 0; i < 9000; i++ {
		stats.observe(7, args, make([]byte, 4), time.Millisecond)
	}
	stats.observe(14, []byte{0}, nil, time.Millisecond)
	for i := 0; i < 12; i++ {
		reply := make([]byte, 4)
		binary.BigEndian.PutUint32(reply, 70)
		stats.observe(21, args, reply, time.Millisecond)
	}
	if len(stats.faults) != 8 || stats.procedures[21].Nonzero != 12 {
		t.Fatal("wrong bound or lost total")
	}
	w := stats.faults[0]
	if len(w) != 33 || w[0].Seq != 8970 || !w[30].SameHandle || w[31].SameHandle || w[32].Seq != 9002 || w[32].Status != 70 {
		t.Fatal("incorrect window")
	}
	data, err := json.Marshal(w)
	if err != nil || bytes.Contains(data, []byte("87,87,")) || bytes.Contains(data, []byte("handle")) {
		t.Fatal("trace disclosure")
	}
}
