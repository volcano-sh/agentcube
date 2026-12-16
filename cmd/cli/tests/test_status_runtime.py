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
from unittest.mock import MagicMock, patch

import pytest

from agentcube.runtime import status_runtime
from agentcube.runtime.status_runtime import StatusRuntime
from agentcube.services.k8s_provider import KubernetesProvider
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
    """StatusRuntime for the agentcube provider, whose own namespace is 'default'."""
    with patch.object(status_runtime, "AgentCubeProvider") as provider_cls, \
            patch.object(status_runtime, "MetadataService") as metadata_cls:
        provider = provider_cls.return_value
        provider.namespace = "default"
        provider.get_agent_runtime.return_value = {"status": {"status": "Ready"}}
        runtime = StatusRuntime(provider="agentcube")
        yield runtime, provider, metadata_cls.return_value


@pytest.fixture
def k8s_runtime():
    """StatusRuntime for the k8s provider, whose own namespace is 'default'."""
    with patch.object(status_runtime, "KubernetesProvider") as provider_cls, \
            patch.object(status_runtime, "MetadataService") as metadata_cls:
        provider = provider_cls.return_value
        provider.namespace = "default"
        provider.get_agent_status.return_value = {"status": "ready"}
        runtime = StatusRuntime(provider="k8s")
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
        assert result["k8s_deployment"]["namespace"] == "team-a"

    @pytest.mark.parametrize("k8s_deployment", [None, {"type": "AgentRuntime"}])
    def test_falls_back_to_provider_namespace(self, agentcube_runtime, k8s_deployment):
        runtime, provider, metadata_service = agentcube_runtime
        metadata_service.load_metadata.return_value = _metadata(k8s_deployment)

        runtime.get_status(Path("."))

        provider.get_agent_runtime.assert_called_once_with("hello-agent", "default")


class TestK8sProviderStatus:

    def test_uses_published_namespace(self, k8s_runtime):
        runtime, provider, metadata_service = k8s_runtime
        metadata_service.load_metadata.return_value = _metadata(
            {"deployment_name": "hello-agent", "namespace": "team-a"}
        )

        runtime.get_status(Path("."))

        provider.get_agent_status.assert_called_once_with("hello-agent", namespace="team-a")

    @pytest.mark.parametrize("k8s_deployment", [None, {"deployment_name": "hello-agent"}])
    def test_falls_back_to_provider_namespace(self, k8s_runtime, k8s_deployment):
        runtime, provider, metadata_service = k8s_runtime
        metadata_service.load_metadata.return_value = _metadata(k8s_deployment)

        runtime.get_status(Path("."))

        provider.get_agent_status.assert_called_once_with("hello-agent", namespace="default")


class TestKubernetesProviderGetAgentStatus:

    @pytest.fixture
    def provider(self):
        # Skip __init__ so no kubeconfig or cluster is needed.
        provider = KubernetesProvider.__new__(KubernetesProvider)
        provider.namespace = "default"
        provider.verbose = False
        provider.apps_api = MagicMock()
        provider.core_api = MagicMock()
        deployment = provider.apps_api.read_namespaced_deployment.return_value
        deployment.spec.replicas = 1
        deployment.status.ready_replicas = 1
        deployment.status.available_replicas = 1
        provider.core_api.read_namespaced_service.return_value.spec.ports = [
            MagicMock(node_port=30080)
        ]
        provider.core_api.list_namespaced_pod.return_value.items = []
        return provider

    def test_queries_given_namespace(self, provider):
        result = provider.get_agent_status("hello-agent", namespace="team-a")

        provider.apps_api.read_namespaced_deployment.assert_called_once_with(
            name="hello-agent", namespace="team-a"
        )
        provider.core_api.read_namespaced_service.assert_called_once_with(
            name="hello-agent", namespace="team-a"
        )
        provider.core_api.list_namespaced_pod.assert_called_once_with(
            namespace="team-a", label_selector="app=hello-agent"
        )
        assert result["namespace"] == "team-a"

    def test_defaults_to_provider_namespace(self, provider):
        result = provider.get_agent_status("hello-agent")

        provider.apps_api.read_namespaced_deployment.assert_called_once_with(
            name="hello-agent", namespace="default"
        )
        assert result["namespace"] == "default"
