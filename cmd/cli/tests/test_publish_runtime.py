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

"""Tests for the result returned by PublishRuntime."""

import tempfile
from pathlib import Path
from unittest.mock import MagicMock, patch

from agentcube.services.metadata_service import AgentMetadata


@patch("agentcube.runtime.publish_runtime.KubernetesProvider")
@patch("agentcube.runtime.publish_runtime.DockerService")
@patch("agentcube.runtime.publish_runtime.MetadataService")
def test_k8s_publish_result_includes_agent_fields(
    MockMetaSvc, MockDockerSvc, MockK8sProvider
):
    from agentcube.runtime.publish_runtime import PublishRuntime

    meta = AgentMetadata(
        agent_name="hello-k8s",
        entrypoint="python main.py",
        port=8080,
        build_mode="local",
        image={"repository_url": "localhost:5001/hello-k8s:latest"},
    )
    mock_meta_svc = MockMetaSvc.return_value
    mock_meta_svc.load_metadata.return_value = meta

    mock_provider = MagicMock()
    mock_provider.deploy_agent.return_value = {
        "deployment_name": "hello-k8s",
        "service_name": "hello-k8s",
        "namespace": "team-a",
        "replicas": 1,
        "container_port": 8080,
        "node_port": 30080,
        "service_url": "http://localhost:30080",
    }
    mock_provider.wait_for_deployment_ready.return_value = None
    MockK8sProvider.return_value = mock_provider

    runtime = PublishRuntime(verbose=False, provider="k8s")
    runtime.metadata_service = mock_meta_svc
    runtime.docker_service = MockDockerSvc.return_value

    with tempfile.TemporaryDirectory() as tmpdir:
        result = runtime.publish(
            Path(tmpdir),
            provider="k8s",
            namespace="team-a",
            image_url="localhost:5001/hello-k8s",
        )

    assert result["agent_name"] == "hello-k8s"
    assert result["agent_id"] == "hello-k8s"
    assert result["agent_endpoint"] == "http://localhost:30080"
    assert result["namespace"] == "team-a"
    assert result["node_port"] == 30080
    assert result["status"] == "deployed"
