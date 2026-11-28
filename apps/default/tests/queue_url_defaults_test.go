// Copyright 2023-2026 Ant Investor Ltd
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tests_test

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/frame/v3/frametests"
	"github.com/pitabwire/frame/v3/frametests/definition"
	"github.com/pitabwire/frame/v3/frametests/deps/testnats"
	_ "github.com/pitabwire/natspubsub" // registers the nats:// pubsub scheme
	"github.com/stretchr/testify/suite"
	"gocloud.dev/pubsub"

	appconfig "github.com/antinvestor/service-trustage/apps/default/config"
)

// QueueURLDefaultsSuite opens the built-in JetStream queue URLs against a real
// NATS server through natspubsub, the driver production uses.
type QueueURLDefaultsSuite struct {
	frametests.FrameBaseTestSuite

	natsHost *url.URL
	cfg      appconfig.Config
}

func TestQueueURLDefaultsSuite(t *testing.T) {
	suite.Run(t, new(QueueURLDefaultsSuite))
}

func (s *QueueURLDefaultsSuite) SetupSuite() {
	s.InitResourceFunc = func(_ context.Context) []definition.TestResource {
		return []definition.TestResource{testnats.New()}
	}
	s.FrameBaseTestSuite.SetupSuite()

	ds := s.Resources()[0].GetDS(context.Background())
	host, err := url.Parse(string(ds))
	s.Require().NoError(err)
	s.natsHost = host

	cfg, err := config.FromEnv[appconfig.Config]()
	s.Require().NoError(err)
	s.cfg = cfg
}

// againstTestServer points a default queue URL at the test NATS server while
// keeping every query parameter.
func (s *QueueURLDefaultsSuite) againstTestServer(raw string) string {
	u, err := url.Parse(raw)
	s.Require().NoError(err)
	u.Host = s.natsHost.Host
	u.User = s.natsHost.User
	return u.String()
}

func (s *QueueURLDefaultsSuite) TestDefaultTopicURLsOpen() {
	ctx := s.T().Context()
	for name, raw := range map[string]string{
		"exec dispatch": s.cfg.QueueExecDispatchURL,
		"event ingest":  s.cfg.QueueEventIngestURL,
	} {
		s.Run(name, func() {
			topic, err := pubsub.OpenTopic(ctx, s.againstTestServer(raw))
			s.Require().NoError(err, "natspubsub must decode the default URL %q", raw)
			s.Require().NoError(topic.Shutdown(ctx))
		})
	}
}

func (s *QueueURLDefaultsSuite) TestDefaultSubscriptionURLsOpen() {
	ctx := s.T().Context()
	for name, raw := range map[string]string{
		"exec worker":  s.cfg.QueueExecWorkerURL,
		"event router": s.cfg.QueueEventRouterURL,
	} {
		s.Run(name, func() {
			sub, err := pubsub.OpenSubscription(ctx, s.againstTestServer(raw))
			s.Require().NoError(err, "natspubsub must decode the default URL %q", raw)
			s.Require().NoError(sub.Shutdown(ctx))
		})
	}
}

// The dispatch publisher and exec worker share the wf-executions stream; a
// message published on one must reach the other.
func (s *QueueURLDefaultsSuite) TestExecDispatchReachesExecWorker() {
	ctx, cancel := context.WithTimeout(s.T().Context(), 30*time.Second)
	defer cancel()

	sub, err := pubsub.OpenSubscription(ctx, s.againstTestServer(s.cfg.QueueExecWorkerURL))
	s.Require().NoError(err)
	defer func() { _ = sub.Shutdown(context.Background()) }()

	topic, err := pubsub.OpenTopic(ctx, s.againstTestServer(s.cfg.QueueExecDispatchURL))
	s.Require().NoError(err)
	defer func() { _ = topic.Shutdown(context.Background()) }()

	s.Require().NoError(topic.Send(ctx, &pubsub.Message{Body: []byte("exec-1")}))

	msg, err := sub.Receive(ctx)
	s.Require().NoError(err)
	msg.Ack()
	s.Equal("exec-1", string(msg.Body))
}
