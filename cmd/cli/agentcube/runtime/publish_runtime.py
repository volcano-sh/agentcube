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
Publish runtime for AgentCube.

This module implements the publish command functionality, handling
the publishing of agent images to AgentCube.
"""

import logging
from pathlib import Path
from typing import Any, Dict

from agentcube.services.docker_service import DockerService
from agentcube.services.metadata_service import MetadataService
from agentcube.services.agentcube_provider import AgentCubeProvider

logger = logging.getLogger(__name__)


class PublishRuntime:
    """Runtime for the publish command."""

    def __init__(self, verbose: bool = False) -> None:
        self.verbose = verbose
        self.metadata_service = MetadataService(verbose=verbose)
        self.docker_service = DockerService(verbose=verbose)

        # Provider for AgentRuntime CR deployments
        self.agentcube_provider = None

        if self.verbose:
            logging.basicConfig(level=logging.DEBUG)

    def publish(
        self,
        workspace_path: Path,
        **options: Any
    ) -> Dict[str, Any]:
        """
        Publish the agent to AgentCube.

        Args:
            workspace_path: Path to the agent workspace directory
            **options: Additional publish options

        Returns:
            Dict containing publish results

        Raises:
            ValueError: If publish fails
        """
        if self.verbose:
            logger.info(f"Starting publish process for workspace: {workspace_path}")

        namespace = str(options.get('namespace', 'default'))

        # Load metadata early to prepare image
        metadata = self.metadata_service.load_metadata(workspace_path)

        # Prevent dry-run builds from being published
        image_info = metadata.image
        if image_info and image_info.get("dry_run"):
            raise ValueError(
                "Cannot publish a dry-run/simulated build image. "
                "Please run a real build (local or cloud build without --dry-run) before publishing."
            )

        # Delete session_id from metadata if it exists
        if metadata.session_id:
            if self.verbose:
                logger.info(f"Removing session_id: {metadata.session_id} from metadata")
            metadata.session_id = None
            self.metadata_service.save_metadata(workspace_path, metadata)
            metadata = self.metadata_service.load_metadata(workspace_path)

        if not metadata.router_url or not metadata.workload_manager_url:
            raise ValueError(
                "Missing required configuration for AgentCube provider. "
                "Please ensure 'router_url' and 'workload_manager_url' are set in agent_metadata.yaml."
            )

        # Determine the final image URL for deployment, potentially pushing it
        # This will handle the logic of using metadata registry or explicit --image-url
        final_image_url = self._prepare_image_for_publishing(workspace_path, metadata, options)

        # Override options['image_url'] with the resolved final_image_url
        options['image_url'] = final_image_url

        try:
            self.agentcube_provider = AgentCubeProvider(verbose=self.verbose, namespace=namespace)
        except Exception as e:
            logger.warning(f"Failed to initialize AgentCube provider for CRD: {e}")
        return self._publish_cr_to_k8s(workspace_path, metadata, **options)

    def _publish_cr_to_k8s(
        self,
        workspace_path: Path,
        metadata,
        **options: Any
    ) -> Dict[str, Any]:
        """
        Publish the agent to Kubernetes cluster using AgentRuntime CR.

        Args:
            workspace_path: Path to the agent workspace directory
            metadata: AgentMetadata object
            **options: Additional publish options

        Returns:
            Dict containing publish results

        Raises:
            ValueError: If publish fails
        """
        if self.verbose:
            logger.info(f"Publishing to K8s cluster (AgentRuntime CR) for workspace: {workspace_path}")

        if not self.agentcube_provider:
            raise RuntimeError(
                "AgentCube provider is not initialized. Ensure Kubernetes is configured."
            )

        # Image URL is already resolved in publish()
        image_url = options.get('image_url')
        if not image_url:
            raise ValueError("Image URL must be provided or configured in metadata.")

        if not metadata.readiness_probe_path or not metadata.readiness_probe_port:
            raise ValueError(
                "Missing required configuration for readiness probe. "
                "Please ensure 'readiness_probe_path' and 'readiness_probe_port' are set in agent_metadata.yaml."
            )

        # Merge user-defined env from metadata with any env_vars from options
        env_vars = dict(metadata.env) if metadata.env else {}
        if options.get('env_vars'):
            env_vars.update(options['env_vars'])

        # Step 3: Deploy AgentRuntime CR
        try:
            k8s_info = self.agentcube_provider.deploy_agent_runtime(
                agent_name=metadata.agent_name,
                image_url=image_url,
                port=metadata.port,
                entrypoint=metadata.entrypoint,
                env_vars=env_vars or None,
                workload_manager_url=metadata.workload_manager_url,
                router_url=metadata.router_url,
                readiness_probe_path=metadata.readiness_probe_path,
                readiness_probe_port=metadata.readiness_probe_port
            )
        except Exception as e:
            raise RuntimeError(f"Failed to deploy AgentRuntime CR to K8s: {str(e)}")

        # Step 4: Update metadata with K8s deployment information
        updates = {
            "agent_id": k8s_info["deployment_name"],
            "k8s_deployment": {
                **k8s_info,
                "type": "AgentRuntime",
            }
        }

        # Use provided endpoint or fall back to router_url from metadata
        endpoint = options.get('agent_endpoint') or metadata.agent_endpoint
        if not endpoint:
            raise ValueError("Please enter the endpoint for the agent")

        self.metadata_service.update_metadata(workspace_path, updates)

        result = {
            "agent_name": metadata.agent_name,
            "agent_id": k8s_info["deployment_name"],
            "deployment_name": k8s_info["deployment_name"],
            "namespace": k8s_info["namespace"],
            "status": "deployed",
            "agent_endpoint": endpoint,
        }

        if self.verbose:
            logger.info(f"K8s publish (AgentRuntime CR) completed: {result}")

        return result

    def _prepare_image_for_publishing(
        self,
        workspace_path: Path,
        metadata,
        options: Dict[str, Any]
    ) -> str:
        """Prepare the container image for publishing."""
        image_info = metadata.image
        if image_info and image_info.get("dry_run"):
            raise ValueError(
                "Cannot publish a dry-run/simulated build image. "
                "Please run a real build (local or cloud build without --dry-run) before publishing."
            )

        build_mode = options.get('build_mode')
        if not build_mode:
            if image_info and isinstance(image_info, dict):
                build_mode = image_info.get("build_mode")
            if not build_mode:
                build_mode = metadata.build_mode

        if build_mode == 'local':
            return self._prepare_local_image(workspace_path, metadata, options)
        elif build_mode == 'cloud':
            return self._prepare_cloud_image(workspace_path, metadata, options)
        else:
            raise ValueError(f"Unsupported build mode for publishing: {build_mode}")

    def _prepare_local_image(
        self,
        workspace_path: Path,
        metadata,
        options: Dict[str, Any]
    ) -> str:
        """Prepare locally built image for publishing."""
        if self.verbose:
            logger.info("Preparing local image for publishing")

        # Get image information from metadata
        image_info = metadata.image
        local_image_name = image_info.get("repository_url")

        if not local_image_name:
            raise ValueError("No local image found. Build the agent first.")

        # Determine registry and credentials
        # CLI options take precedence over metadata
        target_registry_url = options.get('image_url') or metadata.registry_url
        target_username = options.get('image_username') or metadata.registry_username
        target_password = options.get('image_password') or metadata.registry_password

        final_image_to_deploy = ""

        if target_registry_url:
            # We have a registry to push to
            if self.verbose:
                logger.info(f"Pushing image to repository: {target_registry_url}")

            push_result = self.docker_service.push_image(
                image_name=local_image_name,
                registry_url=target_registry_url,
                username=target_username,
                password=target_password
            )
            final_image_to_deploy = push_result["pushed_image"]

            if self.verbose:
                logger.info(f"Image pushed successfully: {final_image_to_deploy}")
        else:
            # No registry specified, expect a pre-built image URL for deployment
            # Check if options explicitly provided an image_url which is to be used directly
            final_image_to_deploy = options.get('image_url')

            if not final_image_to_deploy:
                raise ValueError(
                    "No registry URL provided in metadata or via --image-url option. "
                    "Please provide an image URL via --image-url for direct deployment."
                )
            if self.verbose:
                logger.info(f"Using pre-existing image for deployment: {final_image_to_deploy}")


        return final_image_to_deploy

    def _prepare_cloud_image(
        self,
        workspace_path: Path,
        metadata,
        options: Dict[str, Any]
    ) -> str:
        """Prepare cloud-built image for publishing."""
        if self.verbose:
            logger.info("Using cloud-built image")

        # For cloud build mode, the image should already be in a registry
        image_info = metadata.image
        cloud_image_url = image_info.get("repository_url")

        if not cloud_image_url:
            raise ValueError("No cloud image URL found in metadata")

        return cloud_image_url

    def _update_publish_metadata(self, workspace_path: Path, agent_info: Dict[str, Any]) -> None:
        """Update metadata with publish information."""
        updates = {
            "agent_id": agent_info["agent_id"],
            "agent_endpoint": agent_info["agent_endpoint"],
            "version": agent_info.get("version", "latest")
        }

        self.metadata_service.update_metadata(workspace_path, updates)

        if self.verbose:
            logger.debug(f"Updated metadata with publish info: {updates}")
