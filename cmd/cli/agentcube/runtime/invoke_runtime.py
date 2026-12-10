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
Invoke runtime for AgentCube.

This module implements the invoke command functionality, handling
the invocation of published agents via AgentCube.
"""

import asyncio
import logging
from pathlib import Path
from typing import Tuple, Any, Dict, Optional

from agentcube.services.metadata_service import MetadataService
from agentcube.services.k8s_provider import KubernetesProvider
from agentcube.services.agentcube_provider import AgentCubeProvider

logger = logging.getLogger(__name__)

SESSION_HEADER = "X-Agentcube-Session-Id"
SESSION_NOT_FOUND_CODE = "SESSION_NOT_FOUND"


def _get_header(headers: Optional[Dict[str, str]], name: str) -> Optional[str]:
    """Return the value of header name, compared case-insensitively, or None."""
    for key, value in (headers or {}).items():
        if key.lower() == name.lower():
            return value
    return None


def _is_session_not_found(response: Any) -> bool:
    """Return True if the router reported that the requested session is gone."""
    if response.status_code != 404:
        return False
    # Responses forwarded from the sandbox always carry the session header,
    # while the router's own SESSION_NOT_FOUND error does not. This keeps an
    # app-level 404 that happens to use the same code from clearing a live session.
    if SESSION_HEADER in response.headers:
        return False
    try:
        body = response.json()
    except ValueError:
        return False
    return isinstance(body, dict) and body.get("code") == SESSION_NOT_FOUND_CODE


class InvokeRuntime:
    """Runtime for the invoke command."""

    def __init__(self, verbose: bool = False, provider: str = "agentcube") -> None:
        self.verbose = verbose
        self.provider = provider
        self.metadata_service = MetadataService(verbose=verbose)

        # Providers for K8s deployments
        self.agentcube_provider = None         # For agentcube provider (CRD)
        self.k8s_provider = None    # For k8s provider (Deployment/Service)

        if provider == "agentcube":
            try:
                self.agentcube_provider = AgentCubeProvider(verbose=verbose)
            except Exception as e:
                logger.warning(f"Failed to initialize AgentCube provider for CRD: {e}")
        elif provider == "k8s":
            try:
                self.k8s_provider = KubernetesProvider(verbose=verbose)
            except Exception as e:
                logger.warning(f"Failed to initialize standard K8s provider: {e}")

        if verbose:
            logging.basicConfig(level=logging.DEBUG)

    def invoke(
        self,
        workspace_path: Path,
        payload: Dict[str, Any],
        headers: Optional[Dict[str, str]] = None
    ) -> Any:
        """
        Invoke a published agent.

        Args:
            workspace_path: Path to the agent workspace directory
            payload: JSON payload to send to the agent
            headers: Optional HTTP headers

        Returns:
            Agent response

        Raises:
            ValueError: If invocation fails
        """
        if self.verbose:
            logger.info(f"Starting agent invocation for workspace: {workspace_path}")

        # Step 1: Load metadata and validate agent is published
        metadata, agent_id, base_endpoint = self._validate_invoke_prerequisites(workspace_path)

        # Determine final endpoint based on deployment type
        final_endpoint = base_endpoint
        if metadata.k8s_deployment and metadata.k8s_deployment.get("type") == "AgentRuntime":
            namespace = metadata.k8s_deployment.get("namespace", "default")
            agent_name = metadata.agent_name
            # Ensure base_endpoint doesn't have trailing slash
            base = base_endpoint.rstrip("/")
            final_endpoint = f"{base}/v1/namespaces/{namespace}/agent-runtimes/{agent_name}/invocations/"

            if self.verbose:
                logger.info(f"Constructed AgentRuntime invocation URL: {final_endpoint}")

        # A session ID passed explicitly by the user takes precedence, and the
        # CLI then leaves the saved session_id in metadata untouched.
        headers = dict(headers or {})
        manage_session = _get_header(headers, SESSION_HEADER) is None
        if manage_session and metadata.session_id:
            headers[SESSION_HEADER] = metadata.session_id

        # Step 2: Invoke the agent
        response = asyncio.run(self._invoke_agent_via_agentcube(
            agent_id=agent_id,
            payload=payload,
            headers=headers,
            endpoint=final_endpoint,
            workspace_path=workspace_path,
            manage_session=manage_session,
        ))

        if self.verbose:
            logger.info(f"Agent invoked successfully: {agent_id}")

        return response

    def _validate_invoke_prerequisites(self, workspace_path: Path) -> Tuple[Any, str, str]:
        """Validate that the workspace is ready for invocation."""
        # Load metadata
        metadata = self.metadata_service.load_metadata(workspace_path)

        # Check if agent is published
        agent_id = metadata.agent_id
        if not agent_id:
            raise ValueError(
                "Agent is not published yet. Run 'agentcube publish' first."
            )

        endpoint = metadata.agent_endpoint

        if not endpoint:
            raise ValueError(
                "Agent endpoint is not available in metadata. "
                "Please publish with --endpoint or ensure router_url is set."
            )

        if self.verbose:
            logger.debug(f"Invocation prerequisites validated: agent_id={agent_id}, endpoint={endpoint}")

        return metadata, agent_id, endpoint

    async def _invoke_agent_via_agentcube(
        self,
        agent_id: str,
        payload: Dict[str, Any],
        headers: Optional[Dict[str, str]],
        endpoint: str,
        workspace_path: Path,
        manage_session: bool = True,
    ) -> Any:
        """Invoke the agent via AgentCube API."""
        if self.verbose:
            logger.info(f"Invoking agent {agent_id} at {endpoint}")

        try:
            # Try direct HTTP invocation first (for local testing)
            if endpoint.startswith("http"):
                response = await self._direct_http_invocation(
                    endpoint, payload, headers, workspace_path, manage_session=manage_session
                )

            return response

        except Exception as e:
            raise RuntimeError(f"Failed to invoke agent {agent_id}: {str(e)}")

    async def _direct_http_invocation(
        self,
        endpoint: str,
        payload: Dict[str, Any],
        headers: Optional[Dict[str, str]],
        workspace_path: Path,
        manage_session: bool = True,
    ) -> Dict[str, Any]:
        """Perform direct HTTP invocation of the agent.

        When manage_session is True, the session ID returned by the router is
        saved to agent_metadata.yaml, and a saved session that the router no
        longer knows (404 SESSION_NOT_FOUND) is cleared from it. When the user
        passed the session header explicitly, metadata is left untouched.
        """
        import httpx

        # Prepare request headers
        request_headers = {"Content-Type": "application/json"}
        if headers:
            request_headers.update(headers)

        session_error = None
        try:
            # Increase timeout for long-running agent tasks
            timeout = httpx.Timeout(
                connect=10.0,      # 10 seconds to connect
                read=300.0,        # 5 minutes to read response (agent processing)
                write=10.0,        # 10 seconds to write request
                pool=10.0          # 10 seconds to acquire connection from pool
            )

            async with httpx.AsyncClient(timeout=timeout) as client:
                if self.verbose:
                    logger.info(f"Making HTTP POST request to {endpoint}")

                response = await client.post(
                    endpoint,
                    json=payload,
                    headers=request_headers
                )
                sent_session_id = _get_header(request_headers, SESSION_HEADER)
                if sent_session_id and _is_session_not_found(response):
                    session_error = self._handle_session_not_found(
                        workspace_path, sent_session_id, manage_session
                    )
                else:
                    response.raise_for_status()

                    # Save session ID from response header
                    if manage_session and SESSION_HEADER in response.headers:
                        session_id = response.headers[SESSION_HEADER]
                        self.metadata_service.update_metadata(workspace_path, {"session_id": session_id})

                    # Try to parse JSON response
                    try:
                        return response.json()
                    except Exception:
                        # If not JSON, return text response
                        return {
                            "response": response.text,
                            "status_code": response.status_code,
                            "headers": dict(response.headers)
                        }

        except httpx.TimeoutException as e:
            if self.verbose:
                logger.error(f"Request to {endpoint} timed out: {e}")
            raise RuntimeError(f"Agent request timed out: {e}")

        except httpx.ConnectError as e:
            if self.verbose:
                logger.error(
                    f"Could not connect to {endpoint}. "
                    "Please check if the agent is running and the endpoint is correct."
                )
            raise RuntimeError(f"Could not connect to agent at {endpoint}: {e}")

        except httpx.HTTPStatusError as e:
            if self.verbose:
                logger.error(f"HTTP error from {endpoint}: {e.response.status_code}")
            raise RuntimeError(f"Agent returned error {e.response.status_code}: {e.response.text}")

        except Exception as e:
            raise RuntimeError(f"HTTP invocation failed: {str(e)}")

        # Only reached when the router reported the session as not found.
        raise RuntimeError(session_error)

    def _handle_session_not_found(self, workspace_path: Path, sent_session_id: str, manage_session: bool) -> str:
        """Clear a stale saved session if needed and return the error message to show."""
        if not manage_session:
            return (
                f"Session {sent_session_id} has expired or no longer exists. "
                f"Remove or update the {SESSION_HEADER} header and re-run the command."
            )
        # Only clear the saved session if it is still the one that was sent, so a
        # late 404 from an earlier invoke does not wipe out a newer session.
        saved_session_id = self.metadata_service.load_metadata(workspace_path).session_id
        if saved_session_id == sent_session_id:
            self.metadata_service.update_metadata(workspace_path, {"session_id": None})
        elif saved_session_id:
            return (
                f"Session {sent_session_id} has expired or no longer exists. "
                "agent_metadata.yaml already holds a different session; re-run the command to use it."
            )
        return (
            f"Session {sent_session_id} has expired or no longer exists. "
            "It has been cleared from agent_metadata.yaml; re-run the command to start a new session."
        )
