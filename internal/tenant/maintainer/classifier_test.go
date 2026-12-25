package maintainer_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/a0love/yabot/internal/platform/classifier"
)

const classifierPath = basePath + "/classifier"

type classifierFixture struct {
	check, review             classifier.Result
	checkErr, reviewErr, down error
	delay                     time.Duration // Of each check and review.
	calls                     []string
	deadlines                 []time.Time
}

func (c *classifierFixture) Check(ctx context.Context, m classifier.Message) (classifier.Result, error) {
	c.called(ctx, "check "+m.Text+"/"+m.Name+"/"+m.Bio)
	return c.check, c.checkErr
}

func (c *classifierFixture) Review(ctx context.Context, m classifier.Message, _ func() bool) (classifier.Result, error) {
	c.called(ctx, "review "+m.Text+"/"+m.Name+"/"+m.Bio)
	return c.review, c.reviewErr
}

func (c *classifierFixture) Health(context.Context) (classifier.Health, error) {
	if c.down != nil {
		return classifier.Health{}, c.down
	}
	return classifier.Health{Model: "abc", Review: true}, nil
}

func (c *classifierFixture) called(ctx context.Context, call string) {
	deadline, _ := ctx.Deadline()
	c.calls, c.deadlines = append(c.calls, call), append(c.deadlines, deadline)
	time.Sleep(c.delay)
}

func TestClassifierStatus(t *testing.T) {
	for name, test := range map[string]struct {
		classifier classifierFixture
		want       string
	}{
		"working": {classifierFixture{}, `{"available":true,"model":"abc","review":true}`},
		"down":    {classifierFixture{down: errors.New("refused")}, `{"available":false,"model":"","review":false}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.Classifier = &test.classifier
			response := f.request(t, "GET", classifierPath, "", maintainerID)
			requireStatus(t, response, 200)
			if got := strings.TrimSpace(response.Body.String()); got != test.want {
				t.Errorf("status = %s, want %s", got, test.want)
			}
		})
	}
}

func TestNoClassifierRoutesWithoutService(t *testing.T) {
	f := newFixture(t)
	requireStatus(t, f.request(t, "GET", classifierPath, "", maintainerID), 404)
	requireStatus(t, f.request(t, "POST", classifierPath+"/test", `{"text":"hello"}`, maintainerID), 404)
}

func TestClassifierTestReviewsUnsureMessages(t *testing.T) {
	const text = "secret words"
	sure := classifier.Result{Ad: classifier.No, AdScore: 0.01, Model: "abc"}
	unsure := classifier.Result{Ad: classifier.Unsure, AdScore: 0.4, Model: "abc"}
	hint := classifier.Result{Ad: classifier.No, Profile: true, Model: "abc"}
	certain := classifier.Result{Ad: classifier.Yes, Part: classifier.Text, Profile: true, Model: "abc"}
	reviewed := classifier.Result{Ad: classifier.Yes, AdScore: 0.7, Part: classifier.Name, Model: "abc"}
	const checkCall, reviewCall = "check " + text + "/Mika/my bio", "review " + text + "/Mika/my bio"
	for name, test := range map[string]struct {
		fixture classifierFixture
		always  bool
		calls   []string
		review  *classifier.Result
		failed  bool
	}{
		"sure":                {classifierFixture{check: sure}, false, []string{checkCall}, nil, false},
		"sure but asked for":  {classifierFixture{check: sure, review: reviewed}, true, []string{checkCall, reviewCall}, &reviewed, false},
		"unsure":              {classifierFixture{check: unsure, review: reviewed}, false, []string{checkCall, reviewCall}, &reviewed, false},
		"sent to the profile": {classifierFixture{check: hint, review: reviewed}, false, []string{checkCall, reviewCall}, &reviewed, false},
		"ad in any case":      {classifierFixture{check: certain}, false, []string{checkCall}, nil, false},
		"review not possible": {classifierFixture{check: unsure, reviewErr: errors.New("status 503")}, false, []string{checkCall, reviewCall}, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.Classifier = &test.fixture
			body := fmt.Sprintf(`{"text":%q,"name":"Mika","bio":"my bio","always_review":%t}`, text, test.always)
			response := f.request(t, "POST", classifierPath+"/test", body, maintainerID)
			requireStatus(t, response, 200)
			var got struct {
				Check        classifier.Result
				Review       *classifier.Result
				ReviewFailed bool `json:"review_failed"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Check != test.fixture.check || got.ReviewFailed != test.failed ||
				(got.Review == nil) != (test.review == nil) || got.Review != nil && *got.Review != *test.review {
				t.Errorf("answer = %s", response.Body)
			}
			if fmt.Sprint(test.fixture.calls) != fmt.Sprint(test.calls) {
				t.Errorf("calls = %q, want %q", test.fixture.calls, test.calls)
			}
		})
	}
}

func TestClassifierTestHasOneTimeLimit(t *testing.T) {
	f := newFixture(t)
	fixture := &classifierFixture{check: classifier.Result{Ad: classifier.Unsure}, delay: 20 * time.Millisecond}
	f.deps.Classifier = fixture
	start := time.Now()
	response := f.serve(t, t.Context(), "POST", classifierPath+"/test", `{"text":"hello"}`, maintainerID)
	requireStatus(t, response.ResponseRecorder, 200)
	var got struct {
		Elapsed int64 `json:"elapsed_ms"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || got.Elapsed < 40 || got.Elapsed > time.Since(start).Milliseconds() {
		t.Errorf("elapsed_ms = %d, %v", got.Elapsed, err)
	}
	const limit = 35 * time.Second
	if len(fixture.deadlines) != 2 || !fixture.deadlines[0].Equal(fixture.deadlines[1]) ||
		fixture.deadlines[0].Before(start.Add(limit)) || fixture.deadlines[0].After(time.Now().Add(limit)) {
		t.Errorf("deadlines = %v, want one %v after the start %v", fixture.deadlines, limit, start)
	}
	if !response.deadline.After(fixture.deadlines[0]) {
		t.Errorf("write deadline = %v, want later than %v", response.deadline, fixture.deadlines[0])
	}
}

func TestClassifierTestKeepsTheMessagePrivate(t *testing.T) {
	const message = `{"text":"secret words","name":"Mika Lind","bio":"my bio","always_review":true}`
	for name, fixture := range map[string]classifierFixture{
		"answered":      {check: classifier.Result{Ad: classifier.No}},
		"check failed":  {checkErr: errors.New("refused")},
		"review failed": {reviewErr: errors.New("refused")},
		"no AI service": {reviewErr: classifier.ErrReviewDisabled},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.deps.Classifier = &fixture
			response := f.request(t, "POST", classifierPath+"/test", message, maintainerID)
			seen := fmt.Sprint(f.log.records) + response.Body.String()
			for _, private := range []string{"secret words", "Mika Lind", "my bio"} {
				if strings.Contains(seen, private) {
					t.Errorf("log or answer contains %q: %s", private, seen)
				}
			}
			if failed := fixture.checkErr != nil || fixture.reviewErr != nil; failed != (len(f.log.records) == 1) {
				t.Errorf("log = %v", f.log.records)
			}
			if warned := strings.Contains(seen, "WARN"); warned != strings.Contains(seen, "refused") {
				t.Errorf("log = %v, want a warning only for a service that fails", f.log.records)
			}
		})
	}
}

func TestCanceledClassifierTestIsNoWarning(t *testing.T) {
	f := newFixture(t)
	f.deps.Classifier = &classifierFixture{checkErr: context.Canceled}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f.requestContext(t, ctx, "POST", classifierPath+"/test", `{"text":"hello"}`, maintainerID)
	if len(f.log.records) != 1 || !strings.HasPrefix(f.log.records[0], "INFO ") {
		t.Errorf("log = %v, want one INFO record", f.log.records)
	}
}

func TestClassifierTestFailures(t *testing.T) {
	f := newFixture(t)
	fixture := &classifierFixture{checkErr: errors.New("refused")}
	f.deps.Classifier = fixture
	for name, body := range map[string]string{
		"no text":       `{"text":""}`,
		"long text":     `{"text":"` + strings.Repeat("a", 4097) + `"}`,
		"long name":     `{"text":"hello","name":"` + strings.Repeat("a", 257) + `"}`,
		"long bio":      `{"text":"hello","bio":"` + strings.Repeat("a", 257) + `"}`,
		"unknown field": `{"text":"hello","chat":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			assertError(t, f.request(t, "POST", classifierPath+"/test", body, maintainerID), 400, "bad_request")
		})
	}
	if len(fixture.calls) != 0 {
		t.Errorf("rejected requests reached the service: %q", fixture.calls)
	}
	assertError(t, f.request(t, "POST", classifierPath+"/test", `{"text":"hello"}`, maintainerID), 503, "busy")
}
