package sender

import (
	"container/heap"
	"container/list"
	"math"
	"time"
)

const (
	chatWeightCap = 10_000
	minChatWeight = 1.0 / 64
)

type item struct {
	request           Request
	method            methodClass
	limited           bool
	admissionSeq      uint64
	enqueuedAt        time.Time
	retryAt           time.Time
	dispatchedAt      time.Time
	result            Result
	expireOnAdmission bool
}

// queue needs external synchronization. Callers must validate classes and keep queued requests unchanged.
// The sender keeps one queue for rate-limited requests and one for the rest, so each chat has a FIFO in each.
type queue struct {
	classes          [Background + 1]classQueue
	current          Class
	chatCap          int
	lastAdmissionSeq uint64
	parked           map[int64]struct{}
	weights          map[int64]*chatWeight
	expiry           weightHeap
}

type classQueue struct {
	quantum int
	credit  int
	depth   int
	chats   map[int64]*chatQueue
	active  list.List
	// activeWeight sums the share of every chat in active.
	activeWeight float64
}

type chatQueue struct {
	id       int64
	items    list.List
	active   *list.Element
	weight   float64
	credit   float64
	eligible bool
	// share is the weight counted in activeWeight while the chat is active.
	share float64
}

func newQueue(chatCap int, classWeights [Background + 1]int) *queue {
	if chatCap <= 0 {
		panic("sender: chat capacity must be positive")
	}
	q := &queue{
		current: Deadline,
		chatCap: chatCap,
		parked:  make(map[int64]struct{}),
		weights: make(map[int64]*chatWeight),
	}
	for class := Deadline; class <= Background; class++ {
		if classWeights[class] <= 0 {
			panic("sender: class weights must be positive")
		}
		q.classes[class].quantum = classWeights[class]
		q.classes[class].chats = make(map[int64]*chatQueue)
	}
	return q
}

func (q *queue) push(entry *item) error {
	class, chatID := entry.request.Class, entry.request.ChatID
	if q.chatLen(class, chatID) >= q.chatCap {
		return ErrBusy
	}
	q.lastAdmissionSeq++
	entry.admissionSeq = q.lastAdmissionSeq
	q.insert(entry)
	return nil
}

// requeue restores a previously admitted item without applying the admission limit.
func (q *queue) requeue(entry *item) {
	q.insert(entry)
}

// insert keeps the chat in admission order. A requeued item can become the new head.
func (q *queue) insert(entry *item) {
	class, chatID := entry.request.Class, entry.request.ChatID
	lane := &q.classes[class]
	chat := lane.chats[chatID]
	if chat == nil {
		chat = &chatQueue{id: chatID}
		lane.chats[chatID] = chat
		if _, parked := q.parked[chatID]; !parked {
			q.activate(class, chat)
		}
	}
	lane.depth++
	elem := chat.items.Back()
	for elem != nil && elem.Value.(*item).admissionSeq > entry.admissionSeq {
		elem = elem.Prev()
	}
	if elem == nil {
		chat.items.PushFront(entry)
	} else {
		chat.items.InsertAfter(entry, elem)
	}
}

// next selects the next request by class DRR and chat rotation. A nil canSend permits every live head.
// The predicate only checks eligibility, without mutating the queue, spending tokens, or reserving capacity.
// The caller claims resources after selection.
func (q *queue) next(now time.Time, canSend func(*item) bool) (selected *item, expired []*item) {
	class := q.current
	for range int(Background) {
		selected = q.nextChat(class, now, canSend, &expired)
		if selected == nil {
			class = nextClass(class)
			continue
		}
		for q.current != class {
			q.advanceClass()
		}
		lane := &q.classes[class]
		if lane.credit == 0 {
			lane.credit = lane.quantum
		}
		lane.credit--
		if lane.credit == 0 || lane.active.Len() == 0 {
			q.advanceClass()
		}
		return selected, expired
	}
	return nil, expired
}

func (q *queue) advanceClass() {
	q.classes[q.current].credit = 0
	q.current = nextClass(q.current)
}

func nextClass(class Class) Class {
	if class == Background {
		return Deadline
	}
	return class + 1
}

func (q *queue) nextChat(class Class, now time.Time, canSend func(*item) bool, expired *[]*item) *item {
	lane := &q.classes[class]
	var winner *chatQueue
	var rounds float64
	for elem := lane.active.Front(); elem != nil; {
		chat := elem.Value.(*chatQueue)
		elem = elem.Next()
		head := lane.dropExpired(chat, now, expired)
		if head == nil || (canSend != nil && !canSend(head)) {
			continue
		}

		// The first eligible head guarantees a selection, even if it takes extra rounds.
		if winner == nil {
			q.expireWeights(now)
		}
		chat.addQuantum(q.weightFor(class, chat.id))
		if chat.credit >= 1 {
			return lane.finishChatScan(chat, 0)
		}
		chat.eligible = true
		needed := math.Ceil((1 - chat.credit) / chat.weight)
		if winner == nil || needed < rounds {
			winner, rounds = chat, needed
		}
	}

	if winner == nil {
		return nil
	}
	return lane.finishChatScan(winner, rounds)
}

func (chat *chatQueue) addQuantum(weight float64) {
	if chat.weight != weight {
		chat.weight = weight
		chat.credit = 0
	}
	if chat.credit < 1 {
		chat.credit += weight
	}
}

// dropExpired removes every expired item at the head of the chat. A chat with items left keeps its place in the ring.
func (lane *classQueue) dropExpired(chat *chatQueue, now time.Time, expired *[]*item) *item {
	for head := chat.items.Front(); head != nil; head = chat.items.Front() {
		entry := head.Value.(*item)
		deadline := entry.request.Deadline
		if deadline.IsZero() || now.Before(deadline) {
			return entry
		}
		*expired = append(*expired, lane.remove(chat, head))
	}
	return nil
}

func (lane *classQueue) finishChatScan(winner *chatQueue, rounds float64) *item {
	for elem := lane.active.Front(); elem != nil; elem = elem.Next() {
		chat := elem.Value.(*chatQueue)
		if chat.eligible {
			chat.credit = math.FMA(rounds, chat.weight, chat.credit)
			chat.eligible = false
		} else if chat != winner {
			chat.credit = 0
		}
		if chat == winner {
			if rounds == 0 {
				break
			}
			// Chats behind the winner have not started the final round.
			rounds--
		}
	}
	for lane.active.Front() != winner.active {
		lane.active.MoveToBack(lane.active.Front())
	}
	winner.credit = max(0, winner.credit-1)
	entry := lane.remove(winner, winner.items.Front())
	if winner.active != nil && winner.credit < 1 {
		lane.active.MoveToBack(winner.active)
	}
	return entry
}

func (lane *classQueue) remove(chat *chatQueue, elem *list.Element) *item {
	entry := chat.items.Remove(elem).(*item)
	lane.depth--
	if chat.items.Len() == 0 {
		lane.deactivate(chat)
		delete(lane.chats, chat.id)
	}
	return entry
}

func (lane *classQueue) deactivate(chat *chatQueue) {
	if chat.active != nil {
		lane.active.Remove(chat.active)
		chat.active = nil
		chat.credit = 0
		lane.activeWeight -= chat.share
		if lane.active.Len() == 0 {
			lane.activeWeight = 0
		}
	}
}

func (q *queue) activate(class Class, chat *chatQueue) {
	lane := &q.classes[class]
	chat.active = lane.active.PushBack(chat)
	chat.share = q.weightFor(class, chat.id)
	lane.activeWeight += chat.share
}

// reweigh updates activeWeight after the chat's Deadline weight changed.
func (q *queue) reweigh(chatID int64) {
	lane := &q.classes[Deadline]
	if chat := lane.chats[chatID]; chat != nil && chat.active != nil {
		share := q.weightFor(Deadline, chatID)
		lane.activeWeight += share - chat.share
		chat.share = share
	}
}

// turns estimates how many requests the class serves up to and including a new request for the chat, by
// its DRR share.
func (q *queue) turns(class Class, chatID int64, now time.Time) float64 {
	q.expireWeights(now)
	lane := &q.classes[class]
	weight, total, queued := q.weightFor(class, chatID), lane.activeWeight, 0
	chat := lane.chats[chatID]
	if chat != nil {
		queued = chat.items.Len()
	}
	if chat == nil || chat.active == nil {
		total += weight
	}
	return float64(queued+1) * total / weight
}

func (q *queue) park(chatID int64) {
	if _, parked := q.parked[chatID]; parked {
		return
	}
	q.parked[chatID] = struct{}{}
	for class := Deadline; class <= Background; class++ {
		lane := &q.classes[class]
		if chat := lane.chats[chatID]; chat != nil {
			lane.deactivate(chat)
			q.closeEmptyTurn(class)
		}
	}
}

func (q *queue) unpark(chatID int64) {
	if _, parked := q.parked[chatID]; !parked {
		return
	}
	delete(q.parked, chatID)
	for class := Deadline; class <= Background; class++ {
		lane := &q.classes[class]
		if chat := lane.chats[chatID]; chat != nil {
			q.activate(class, chat)
		}
	}
}

func (q *queue) closeEmptyTurn(class Class) {
	lane := &q.classes[class]
	if q.current == class && lane.credit > 0 && lane.active.Len() == 0 {
		q.advanceClass()
	}
}

func (q *queue) depth(class Class) int {
	return q.classes[class].depth
}

func (q *queue) empty() bool {
	return q.depth(Deadline)+q.depth(Decision)+q.depth(Interactive)+q.depth(Background) == 0
}

func (q *queue) chatLen(class Class, chatID int64) int {
	if chat := q.classes[class].chats[chatID]; chat != nil {
		return chat.items.Len()
	}
	return 0
}

// drain preserves FIFO order within each chat, including parked chats.
func (q *queue) drain(class Class) []*item {
	return q.removeClass(class, nil)
}

// removeClass visits parked chats and preserves FIFO order within each chat.
// A nil predicate removes every item. The predicate must not mutate the queue.
func (q *queue) removeClass(class Class, remove func(*item) bool) []*item {
	lane := &q.classes[class]
	if lane.depth == 0 {
		return nil
	}
	var removed []*item
	if remove == nil {
		removed = make([]*item, 0, lane.depth)
	}
	for _, chat := range lane.chats {
		removed = lane.removeMatching(chat, remove, removed)
	}
	q.closeEmptyTurn(class)
	return removed
}

// A nil predicate removes every item for the chat. The predicate must not mutate the queue.
func (q *queue) removeChat(class Class, chatID int64, remove func(*item) bool) []*item {
	lane := &q.classes[class]
	chat := lane.chats[chatID]
	if chat == nil {
		return nil
	}
	removed := lane.removeMatching(chat, remove, nil)
	q.closeEmptyTurn(class)
	return removed
}

func (lane *classQueue) removeMatching(chat *chatQueue, remove func(*item) bool, out []*item) []*item {
	for elem := chat.items.Front(); elem != nil; {
		next := elem.Next()
		if remove == nil || remove(elem.Value.(*item)) {
			out = append(out, lane.remove(chat, elem))
		}
		elem = next
	}
	return out
}

type chatWeight struct {
	chatID int64
	value  float64
	until  time.Time
	index  int
}

type weightHeap []*chatWeight

func (h weightHeap) Len() int { return len(h) }

func (h weightHeap) Less(i, j int) bool {
	if h[i].until.Equal(h[j].until) {
		return h[i].chatID < h[j].chatID
	}
	return h[i].until.Before(h[j].until)
}

func (h weightHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *weightHeap) Push(x any) {
	weight := x.(*chatWeight)
	weight.index = len(*h)
	*h = append(*h, weight)
}

func (h *weightHeap) Pop() any {
	last := len(*h) - 1
	popped := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	return popped
}

// Evict the earliest expiry when the table exceeds its cap.
func (q *queue) setWeight(chatID int64, w float64, until time.Time) bool {
	if !(w > 0 && w <= 1) {
		return false
	}
	w = max(w, minChatWeight)
	if weight := q.weights[chatID]; weight != nil {
		weight.value = w
		weight.until = until
		heap.Fix(&q.expiry, weight.index)
		q.reweigh(chatID)
		return true
	}
	weight := &chatWeight{chatID: chatID, value: w, until: until}
	q.weights[chatID] = weight
	heap.Push(&q.expiry, weight)
	q.reweigh(chatID)
	if len(q.weights) > chatWeightCap {
		q.evictWeight()
	}
	return true
}

func (q *queue) evictWeight() {
	evicted := heap.Pop(&q.expiry).(*chatWeight)
	delete(q.weights, evicted.chatID)
	q.reweigh(evicted.chatID)
}

func (q *queue) expireWeights(now time.Time) {
	for len(q.expiry) > 0 && !now.Before(q.expiry[0].until) {
		q.evictWeight()
	}
}

func (q *queue) weightFor(class Class, chatID int64) float64 {
	if class == Deadline {
		if weight := q.weights[chatID]; weight != nil {
			return weight.value
		}
	}
	return 1
}
