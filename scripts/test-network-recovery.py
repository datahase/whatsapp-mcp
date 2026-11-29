#!/usr/bin/env python3
import copy
import importlib.util
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

spec = importlib.util.spec_from_file_location('guard', Path(__file__).with_name('repair-container-network.py'))
guard = importlib.util.module_from_spec(spec)
spec.loader.exec_module(guard)


class Recovery(unittest.TestCase):
    def fixture(self, directory):
        return {'Image': 'sha256:fixture', 'State': {'Running': True, 'Health': {'Status': 'healthy'}},
                'Config': {'Image': 'example.invalid/app@sha256:fixture', 'Env': ['TOKEN=synthetic'], 'Labels': {'com.docker.compose.service': 'whatsapp-mcp', 'com.docker.compose.project.working_dir': str(directory)}},
                'HostConfig': {'NetworkMode': 'fixture_default', 'PortBindings': {'8765/tcp': [{'HostPort': '8765'}]}, 'Memory': 4096, 'NanoCpus': 2},
                'NetworkSettings': {'Networks': {}, 'Ports': {}}, 'Mounts': []}

    def test_failed_created_start_uses_existing_container(self):
        with tempfile.TemporaryDirectory() as td:
            before = self.fixture(Path(td))
            before['State'].update(Running=False, Status='created', Error='failed to set up container networking: cannot assign requested address')
            before['HostConfig']['RestartPolicy'] = {'Name': 'unless-stopped'}
            after = copy.deepcopy(before)
            after['State'].update(Running=True, Status='running', Error='')
            after['NetworkSettings'] = {'Networks': {'fixture': {'EndpointID': 'id', 'IPAddress': '172.20.0.2'}}, 'Ports': {'8765/tcp': [{}]}}
            with patch.object(guard, 'inspect', side_effect=[before, after]), patch.object(guard, 'wait_for_addresses') as wait, patch.object(guard.subprocess, 'run') as run:
                guard.repair(Path(td), 'fixture', 'whatsapp-mcp')
                wait.assert_called_once_with(before)
                self.assertEqual(run.call_args.args[0], ['docker', 'start', 'fixture'])

    def test_waits_for_address_then_continues(self):
        info = self.fixture(Path('/synthetic'))
        info['HostConfig']['PortBindings']['8765/tcp'][0]['HostIp'] = '192.0.2.10'
        with patch.object(guard, 'address_ready', side_effect=[False, True]), patch.object(guard.time, 'sleep') as sleep:
            guard.wait_for_addresses(info)
            sleep.assert_called_once_with(2)

    def test_address_wait_is_bounded(self):
        info = self.fixture(Path('/synthetic'))
        info['HostConfig']['PortBindings']['8765/tcp'][0]['HostIp'] = '192.0.2.10'
        with patch.object(guard, 'address_ready', return_value=False), patch.object(guard.time, 'sleep') as sleep:
            with self.assertRaises(RuntimeError):
                guard.wait_for_addresses(info, timeout=0)
            sleep.assert_not_called()

    def test_exited_container_is_not_restarted_even_with_old_error(self):
        info = self.fixture(Path('/synthetic'))
        info['State'].update(Running=False, Status='exited', Error='network error')
        info['HostConfig']['RestartPolicy'] = {'Name': 'unless-stopped'}
        with patch.object(guard, 'inspect', return_value=info), patch.object(guard.subprocess, 'run') as run:
            guard.repair(Path('/synthetic'), 'fixture', 'whatsapp-mcp')
            run.assert_not_called()

    def test_targeted_recovery_and_private_snapshot(self):
        with tempfile.TemporaryDirectory() as td:
            directory = Path(td)
            before = self.fixture(directory)
            after = copy.deepcopy(before)
            after['NetworkSettings'] = {'Networks': {'fixture': {'EndpointID': 'id', 'IPAddress': '172.20.0.2'}}, 'Ports': {'8765/tcp': [{'HostPort': '8765'}]}}
            with patch.object(guard, 'inspect', side_effect=[before, after]), patch.object(guard.subprocess, 'check_output', return_value=b'{"services":{"whatsapp-mcp":{"environment":{"TOKEN":"synthetic"}}}}'), patch.object(guard.subprocess, 'run') as run:
                guard.repair(directory, 'fixture', 'whatsapp-mcp')
                command = run.call_args_list[-1].args[0]
                self.assertIn('--no-deps', command)
                self.assertEqual(command[command.index('--pull') + 1], 'never')
                self.assertEqual(run.call_args.kwargs['env']['WHATSAPP_MCP_IMAGE'], before['Config']['Image'])
            snapshot = next(directory.glob('backups/*/container-before.json'))
            self.assertEqual(snapshot.stat().st_mode & 0o777, 0o600)

    def test_unapplied_credentials_are_not_deployed(self):
        with tempfile.TemporaryDirectory() as td:
            info = self.fixture(Path(td))
            config = b'{"services":{"whatsapp-mcp":{"environment":{"TOKEN":"changed"}}}}'
            with patch.object(guard, 'inspect', return_value=info), patch.object(guard.subprocess, 'check_output', return_value=config), patch.object(guard.subprocess, 'run') as run:
                with self.assertRaises(RuntimeError):
                    guard.repair(Path(td), 'fixture', 'whatsapp-mcp')
                run.assert_not_called()

    def test_healthy_or_stopped_is_noop(self):
        with tempfile.TemporaryDirectory() as td:
            info = self.fixture(Path(td))
            for stopped in [True, False]:
                info['State']['Running'] = not stopped
                info['NetworkSettings'] = {'Networks': {'x': {'EndpointID': 'id', 'IPAddress': '172.20.0.2'}}, 'Ports': {'8765/tcp': [{}]}}
                with patch.object(guard, 'inspect', return_value=info), patch.object(guard.subprocess, 'run') as run:
                    guard.repair(Path(td), 'fixture', 'whatsapp-mcp')
                    run.assert_not_called()

    def test_mismatched_deployment_and_check_are_safe(self):
        with tempfile.TemporaryDirectory() as td:
            info = self.fixture(Path(td))
            info['Config']['Labels']['com.docker.compose.service'] = 'other'
            with patch.object(guard, 'inspect', return_value=info), patch.object(guard.subprocess, 'run') as run:
                for check in [True, False]:
                    with self.assertRaises(RuntimeError):
                        guard.repair(Path(td), 'fixture', 'whatsapp-mcp', check)
                run.assert_not_called()


if __name__ == '__main__':
    unittest.main()
