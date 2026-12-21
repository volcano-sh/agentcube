# Copyright The Volcano Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""
Tests for the status command runtime.

Verifies that `agentcube status` queries the namespace the agent was
published to, as recorded in the workspace metadata.
"""

from pathlib import Path
from unittest.mock import patch

import pytest

from agentcube.runtime import status_runtime
from agentcube.runtime.status_runtime import StatusRuntime
from agentcube.services.metadata_service import AgentMetadata


def _metadata(k8s_deployment=None) -> AgentMetadata:
    return AgentMetadata(
        agent_name="hello-agent",
        entrypoint="python main.py",
        agent_id="hello-agent",
        agent_endpoint="http://router:8080",
        k8s_deployment=k8s_deployment,
    )


@pytest.fixture
def agentcube_runtime():
    """StatusRuntime whose provider namespace is 'default'."""
    with patch.object(status_runtime, "AgentCubeProvider") as provider_cls, \
            patch.object(status_runtime, "MetadataService") as metadata_cls:
        provider = provider_cls.return_value
        provider.namespace = "default"
        provider.get_agent_runtime.return_value = {"status": {"status": "Ready"}}
        runtime = StatusRuntime()
        yield runtime, provider, metadata_cls.return_value


class TestAgentCubeProviderStatus:

    def test_uses_published_namespace(self, agentcube_runtime):
        runtime, provider, metadata_service = agentcube_runtime
        metadata_service.load_metadata.return_value = _metadata(
            {"type": "AgentRuntime", "namespace": "team-a"}
        )

        result = runtime.get_status(Path("."))

        provider.get_agent_runtime.assert_called_once_with("hello-agent", "team-a")
        assert result["status"] == "Ready"
        assert result["namespace"] == "team-a"

    @pytest.mark.parametrize("k8s_deployment", [None, {"type": "AgentRuntime"}])
    def test_falls_back_to_provider_namespace(self, agentcube_runtime, k8s_deployment):
        runtime, provider, metadata_service = agentcube_runtime
        metadata_service.load_metadata.return_value = _metadata(k8s_deployment)

        runtime.get_status(Path("."))

        provider.get_agent_runtime.assert_called_once_with("hello-agent", "default")
