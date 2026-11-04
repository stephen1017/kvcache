package cache

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"io"
)

// Snapshot format: magic, then per entry a 1 byte marker, uvarint key length,
// key, uvarint value length, value, varint expiry (unix ns); then a 0 marker
// and a big-endian CRC-32 (IEEE) of everything before it.
const (
	snapshotMagic   = "KVCSNAP1"
	maxSnapshotKey  = 1 << 20
	maxSnapshotItem = 1 << 30
)

// ErrBadSnapshot is returned by Restore for truncated, corrupt or foreign input.
var ErrBadSnapshot = errors.New("cache: snapshot is corrupt or has an unknown format")

// Snapshot writes every live entry to w and returns how many were written.
// Each shard is copied under its read lock, so writes are blocked only briefly.
func (c *Cache) Snapshot(w io.Writer) (int, error) {
	now := c.now().UnixNano()
	crc := crc32.NewIEEE()
	bw := bufio.NewWriter(io.MultiWriter(w, crc))

	if _, err := bw.WriteString(snapshotMagic); err != nil {
		return 0, err
	}

	type item struct {
		key string
		e   entry
	}
	var (
		items []item
		n     int
		buf   [binary.MaxVarintLen64]byte
	)
	for i := range c.shards {
		s := &c.shards[i]
		items = items[:0]
		s.mu.RLock()
		for k, e := range s.items {
			if e.expiresAt > now {
				items = append(items, item{k, e})
			}
		}
		s.mu.RUnlock()

		for _, it := range items {
			bw.WriteByte(1)
			bw.Write(buf[:binary.PutUvarint(buf[:], uint64(len(it.key)))])
			bw.WriteString(it.key)
			bw.Write(buf[:binary.PutUvarint(buf[:], uint64(len(it.e.value)))])
			bw.Write(it.e.value)
			bw.Write(buf[:binary.PutVarint(buf[:], it.e.expiresAt)])
			n++
		}
	}
	bw.WriteByte(0)
	if err := bw.Flush(); err != nil { // bufio.Writer keeps the first write error
		return 0, err
	}
	if err := binary.Write(w, binary.BigEndian, crc.Sum32()); err != nil {
		return 0, err
	}
	return n, nil
}

// Restore loads entries written by Snapshot, skipping those that have expired
// since, and returns how many were loaded. The input is fully verified before
// anything is inserted, so on error the cache is unchanged. Restored entries
// keep their original expiry and are not counted as sets.
func (c *Cache) Restore(r io.Reader) (int, error) {
	type item struct {
		key       string
		value     []byte
		expiresAt int64
	}

	cr := &crcReader{r: bufio.NewReader(r), h: crc32.NewIEEE()}
	magic := make([]byte, len(snapshotMagic))
	if _, err := io.ReadFull(cr, magic); err != nil || string(magic) != snapshotMagic {
		return 0, ErrBadSnapshot
	}

	var items []item
	for {
		marker, err := cr.ReadByte()
		if err != nil {
			return 0, ErrBadSnapshot
		}
		if marker == 0 {
			break
		}
		if marker != 1 {
			return 0, ErrBadSnapshot
		}
		key, err := readBlock(cr, maxSnapshotKey)
		if err != nil {
			return 0, err
		}
		value, err := readBlock(cr, maxSnapshotItem)
		if err != nil {
			return 0, err
		}
		expiresAt, err := binary.ReadVarint(cr)
		if err != nil {
			return 0, ErrBadSnapshot
		}
		items = append(items, item{string(key), value, expiresAt})
	}

	want := cr.h.Sum32()
	var got uint32
	if err := binary.Read(cr.r, binary.BigEndian, &got); err != nil || got != want {
		return 0, ErrBadSnapshot
	}

	now := c.now().UnixNano()
	n := 0
	for _, it := range items {
		if it.expiresAt <= now {
			continue
		}
		c.store(c.shardFor(it.key), it.key, it.value, it.expiresAt, now)
		n++
	}
	return n, nil
}

// readBlock reads a uvarint length (at most limit) followed by that many bytes.
func readBlock(r *crcReader, limit uint64) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil || n > limit {
		return nil, ErrBadSnapshot
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, ErrBadSnapshot
	}
	return b, nil
}

// crcReader hashes exactly the bytes consumed, so the trailing checksum is excluded.
type crcReader struct {
	r *bufio.Reader
	h hash.Hash32
}

// Read reads into p and adds the bytes read to the checksum.
func (c *crcReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	return n, err
}

// ReadByte reads one byte and adds it to the checksum.
func (c *crcReader) ReadByte() (byte, error) {
	b, err := c.r.ReadByte()
	if err == nil {
		c.h.Write([]byte{b})
	}
	return b, err
}
