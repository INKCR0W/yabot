package sender

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func TestQueueExpiredHeadsLeaveChatInPlace(t *testing.T) {
	now := time.Unix(10, 0)
	q := testQueue(256)
	expiredFirst := &item{request: Request{Class: Deadline, ChatID: 1, Deadline: now}}
	expiredSecond := &item{request: Request{Class: Deadline, ChatID: 1, Deadline: now}}
	live := &item{request: Request{Class: Deadline, ChatID: 1, Deadline: now.Add(time.Second)}}
	other := &item{request: Request{Class: Deadline, ChatID: 2}}
	for _, entry := range []*item{expiredFirst, expiredSecond, live, other} {
		if err := q.push(entry); err != nil {
			t.Fatal(err)
		}
	}
	checks := 0
	got, expired := q.next(now, func(*item) bool { checks++; return true })
	if got != live || !slices.Equal(expired, []*item{expiredFirst, expiredSecond}) || checks != 1 {
		t.Fatalf("next = %p, %v after %d checks, want %p after both expired heads and one check", got, expired, checks, live)
	}
	checkQueueRing(t, q)
	if got := mustTake(t, q, now, nil); got != other {
		t.Fatalf("next = %p, want the other chat", got)
	}
}

// checkQueueRing checks that every unparked chat is in its class ring once, without leftover scan state.
func checkQueueRing(t *testing.T, q *queue) {
	t.Helper()
	for class := Deadline; class <= Background; class++ {
		lane := &q.classes[class]
		seen := make(map[int64]bool)
		for elem := lane.active.Front(); elem != nil; elem = elem.Next() {
			chat := elem.Value.(*chatQueue)
			if seen[chat.id] || lane.chats[chat.id] != chat || chat.active != elem {
				t.Fatalf("%v ring holds chat %d twice or out of sync", class, chat.id)
			}
			if chat.eligible {
				t.Fatalf("%v chat %d kept its scan mark", class, chat.id)
			}
			seen[chat.id] = true
		}
		var weight float64
		for elem := lane.active.Front(); elem != nil; elem = elem.Next() {
			chat := elem.Value.(*chatQueue)
			if chat.share != q.weightFor(class, chat.id) {
				t.Fatalf("%v chat %d counts share %v, weight %v", class, chat.id, chat.share, q.weightFor(class, chat.id))
			}
			weight += chat.share
		}
		if math.Abs(lane.activeWeight-weight) > 1e-9 {
			t.Fatalf("%v active weight = %v, ring holds %v", class, lane.activeWeight, weight)
		}
		depth := 0
		for id, chat := range lane.chats {
			_, parked := q.parked[id]
			if chat.items.Len() == 0 || seen[id] == parked {
				t.Fatalf("%v chat %d: %d items, parked %v, in ring %v", class, id, chat.items.Len(), parked, seen[id])
			}
			depth += chat.items.Len()
		}
		if lane.depth != depth {
			t.Fatalf("%v counts depth %d, holds %d", class, lane.depth, depth)
		}
	}
}

type queueModelKey struct {
	message bool
	class   Class
	chat    int64
}

// TestQueueRandomizedModel drives a message queue and an other-request queue the way the sender does
// and checks each against a FIFO model.
func TestQueueRandomizedModel(t *testing.T) {
	for seed := range uint64(40) {
		rng := rand.New(rand.NewPCG(seed, 0x5eed))
		queues := [2]*queue{testQueue(8), testQueue(8)}
		queueFor := func(entry *item) *queue {
			if entry.method == methodMessage {
				return queues[1]
			}
			return queues[0]
		}
		keyOf := func(entry *item) queueModelKey {
			return queueModelKey{entry.method == methodMessage, entry.request.Class, entry.request.ChatID}
		}
		now := time.Unix(10, 0)
		model := make(map[queueModelKey][]*item)
		var taken []*item
		take := func(entry *item) {
			key := keyOf(entry)
			fifo := model[key]
			if len(fifo) == 0 || fifo[0] != entry {
				t.Fatalf("seed %d: took %p, want the head of chat %d in %v", seed, entry, key.chat, key.class)
			}
			model[key] = fifo[1:]
		}
		remove := func(entry *item) {
			key := keyOf(entry)
			i := slices.Index(model[key], entry)
			if i < 0 {
				t.Fatalf("seed %d: removed %p, which is not queued", seed, entry)
			}
			model[key] = slices.Delete(model[key], i, i+1)
		}
		for step := range 3000 {
			class := Deadline + Class(rng.IntN(4))
			chatID := int64(rng.IntN(6)) - 2
			switch op := rng.IntN(10); {
			case op < 4:
				entry := &item{request: Request{Class: class, ChatID: chatID}, method: methodClass(rng.IntN(int(methodClassCount)))}
				if rng.IntN(3) == 0 {
					entry.request.Deadline = now.Add(time.Duration(rng.IntN(5)) * time.Second)
				}
				key := keyOf(entry)
				if err := queueFor(entry).push(entry); err != nil {
					if len(model[key]) < 8 {
						t.Fatalf("seed %d step %d: push rejected below capacity", seed, step)
					}
					break
				}
				model[key] = append(model[key], entry)
			case op < 7:
				blocked := rng.Uint64()
				q := queues[rng.IntN(2)]
				var offered []*item
				got, expired := q.next(now, func(i *item) bool {
					offered = append(offered, i)
					return (blocked>>(uint64(i.request.ChatID+2)*4+uint64(i.request.Class)))&1 == 0
				})
				for _, entry := range expired {
					if !expiresBy(entry, now) || queueFor(entry) != q {
						t.Fatalf("seed %d step %d: expired a live request or one from the other queue", seed, step)
					}
					take(entry)
				}
				for _, entry := range offered {
					if head := model[keyOf(entry)]; len(head) == 0 || head[0] != entry || queueFor(entry) != q {
						t.Fatalf("seed %d step %d: offered %p, which is not the head of its chat in this queue", seed, step, entry)
					}
				}
				if got != nil {
					if expiresBy(got, now) || queueFor(got) != q {
						t.Fatalf("seed %d step %d: selected an expired request or one from the other queue", seed, step)
					}
					take(got)
					taken = append(taken, got)
				}
			case op == 7 && len(taken) > 0:
				i := rng.IntN(len(taken))
				entry := taken[i]
				taken = slices.Delete(taken, i, i+1)
				queueFor(entry).requeue(entry)
				key := keyOf(entry)
				fifo := append(model[key], entry)
				slices.SortFunc(fifo, func(a, b *item) int { return int(a.admissionSeq) - int(b.admissionSeq) })
				model[key] = fifo
			case op == 8:
				for _, q := range queues {
					switch rng.IntN(3) {
					case 0:
						q.park(chatID)
					case 1:
						q.unpark(chatID)
					default:
						q.setWeight(chatID, []float64{.25, .3, .5, 1}[rng.IntN(4)], now.Add(time.Duration(rng.IntN(3))*time.Second))
					}
				}
			case op == 9:
				drop := func(i *item) bool { return i.admissionSeq%3 == 0 }
				whole := rng.IntN(4) == 0
				for _, q := range queues {
					var removed []*item
					if whole {
						removed = q.removeClass(class, drop)
					} else {
						removed = q.removeChat(class, chatID, drop)
					}
					for _, entry := range removed {
						if queueFor(entry) != q {
							t.Fatalf("seed %d step %d: removed %p from the wrong queue", seed, step, entry)
						}
						remove(entry)
					}
				}
			default:
				now = now.Add(time.Duration(rng.IntN(1500)) * time.Millisecond)
			}
			for _, q := range queues {
				checkQueueRing(t, q)
			}
			var depths [2][Background + 1]int
			for key, fifo := range model {
				q := queues[0]
				if key.message {
					q = queues[1]
					depths[1][key.class] += len(fifo)
				} else {
					depths[0][key.class] += len(fifo)
				}
				chat := q.classes[key.class].chats[key.chat]
				if chat == nil {
					if len(fifo) != 0 {
						t.Fatalf("seed %d step %d: chat %d in %v lost %d requests", seed, step, key.chat, key.class, len(fifo))
					}
					continue
				}
				i := 0
				for elem := chat.items.Front(); elem != nil; elem = elem.Next() {
					entry := elem.Value.(*item)
					if i >= len(fifo) || entry != fifo[i] || (entry.method == methodMessage) != key.message {
						t.Fatalf("seed %d step %d: chat %d in %v is out of order", seed, step, key.chat, key.class)
					}
					i++
				}
				if i != len(fifo) {
					t.Fatalf("seed %d step %d: chat %d in %v holds %d requests, want %d", seed, step, key.chat, key.class, i, len(fifo))
				}
			}
			for i, q := range queues {
				for class := Deadline; class <= Background; class++ {
					if got := q.depth(class); got != depths[i][class] {
						t.Fatalf("seed %d step %d: queue %d %v depth %d, model %d", seed, step, i, class, got, depths[i][class])
					}
				}
			}
		}
	}
}
