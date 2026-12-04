package tokenize

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"container/heap"
	_ "embed"
	"encoding/base64"
	"io"
	"strconv"
	"strings"
	"sync"
)

type Kind int

const (
	KindOpenAI Kind = iota
	KindAnthropic
)

//go:embed data/cl100k_base.bpe.txt.gz
var cl100kGz []byte
var (
	vocabOnce sync.Once
	rank      map[string]uint16
	vocabErr  error
)

func loadVocab() (map[string]uint16, error) {
	vocabOnce.Do(func() {
		m := map[string]uint16{}
		gz, err := gzip.NewReader(bytes.NewReader(cl100kGz))
		if err != nil {
			vocabErr = err
			return
		}
		defer gz.Close()
		sc := bufio.NewScanner(gz)
		for sc.Scan() {
			line := sc.Text()
			sp := strings.IndexByte(line, ' ')
			if sp < 0 {
				continue
			}
			r, err := strconv.Atoi(line[sp+1:])
			if err != nil {
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(line[:sp])
			if err != nil {
				continue
			}
			m[string(raw)] = uint16(r)
		}
		if err := sc.Err(); err != nil {
			vocabErr = err
			return
		}
		if len(m) == 0 {
			vocabErr = io.ErrUnexpectedEOF
			return
		}
		rank = m
	})
	return rank, vocabErr
}
func Count(text string, kind Kind) int {
	if obs := countObserver.Load(); obs != nil {
		(*obs)(len(text))
	}
	if text == "" {
		return 0
	}
	r, err := loadVocab()
	if err != nil {
		return Estimate(text)
	}
	return countBPE(r, text)
}
func countBPE(r map[string]uint16, text string) int {
	n := len(text)
	starts := make([]int, n)
	ends := make([]int, n)
	prev := make([]int, n)
	next := make([]int, n)
	for i := 0; i < n; i++ {
		starts[i], ends[i], next[i] = i, i+1, i+1
		prev[i] = i - 1
	}
	next[n-1] = -1
	count := n
	version := make([]int, n)
	var h pairHeap
	recompute := func(i int) {
		if i < 0 || i >= n {
			return
		}
		version[i]++
		j := next[i]
		if j < 0 {
			return
		}
		if rr, ok := r[string(text[starts[i]:ends[i]])+string(text[starts[j]:ends[j]])]; ok {
			heap.Push(&h, adj{rank: rr, idx: i, ver: version[i]})
		}
	}
	for i := 0; i < n-1; i++ {
		recompute(i)
	}
	for h.Len() > 0 {
		a := heap.Pop(&h).(adj)
		i := a.idx
		if a.ver != version[i] {
			continue
		}
		j := next[i]
		if j < 0 {
			continue
		}
		ends[i] = ends[j]
		next[i] = next[j]
		if next[i] >= 0 {
			prev[next[i]] = i
		}
		version[j]++
		count--
		recompute(prev[i])
		recompute(i)
	}
	return count
}

type adj struct {
	rank     uint16
	idx, ver int
}
type pairHeap []adj

func (h pairHeap) Len() int { return len(h) }
func (h pairHeap) Less(i, j int) bool {
	return h[i].rank < h[j].rank || (h[i].rank == h[j].rank && h[i].idx < h[j].idx)
}
func (h pairHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *pairHeap) Push(x any)   { *h = append(*h, x.(adj)) }
func (h *pairHeap) Pop() any     { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }
