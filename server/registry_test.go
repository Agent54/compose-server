/*
   Copyright 2020 Docker Compose CLI authors

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package serve

import (
	"strconv"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/docker/compose/v5/server/errdefs"
)

func TestBuildHistoryRetainsActiveBuildsAndRecentOutput(t *testing.T) {
	builds := newBuildRegistry()
	active := builds.start("active")
	oldest := builds.start("demo")
	builds.finish(oldest, true)
	for range maxFinishedBuilds {
		builds.finish(builds.start("demo"), true)
	}
	assert.Equal(t, len(builds.list()), maxFinishedBuilds+1)
	_, _, _, err := builds.subscribe(oldest)
	assert.Assert(t, errdefs.IsNotFound(err))

	for i := range maxBuildMessages + 1 {
		builds.emit(active, sseMessage{Message: strconv.Itoa(i)})
	}
	messages, _, unsubscribe, err := builds.subscribe(active)
	assert.NilError(t, err)
	defer unsubscribe()
	assert.Equal(t, len(messages), maxBuildMessages)
	assert.Equal(t, messages[0].Message, "1")
	assert.Equal(t, messages[len(messages)-1].Message, strconv.Itoa(maxBuildMessages))
}

func TestExecHistoryEvictsInCompletionOrder(t *testing.T) {
	execs := newExecRegistry()
	execs.start(execProcessState{ExecID: "active", Running: true})
	execs.start(execProcessState{ExecID: "long", Running: true})
	for i := range maxFinishedExecs {
		id := strconv.Itoa(i)
		execs.start(execProcessState{ExecID: id, Running: true})
		execs.finish(id, nil, nil)
	}
	execs.finish("long", nil, nil)
	assert.Equal(t, len(execs.list("")), maxFinishedExecs+1)
	assert.Assert(t, execs.processes["active"].Running)
	assert.Assert(t, execs.processes["long"].EndedAt != nil)
	_, found := execs.processes["0"]
	assert.Assert(t, !found)
}

func TestLogBroadcastDuringDisconnect(t *testing.T) {
	logs := newLogRegistry()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 500 {
			logs.broadcast("demo", sseMessage{Message: "output"})
		}
	}()
	for range 100 {
		_, unsubscribe := logs.subscribe("demo")
		unsubscribe()
	}
	<-done
}
