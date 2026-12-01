"""Static identity guard for the restart-drill fixture image."""
from pathlib import Path
import re
import unittest


class FixtureIdentityTest(unittest.TestCase):
    def test_numeric_user_has_matching_account(self):
        dockerfile = (Path(__file__).parent / "RestartDrills.Dockerfile").read_text()
        user = re.search(r"(?m)^USER\s+(\d+):(\d+)\s*$", dockerfile)
        self.assertIsNotNone(user)
        uid, gid = user.groups()
        self.assertRegex(dockerfile, rf"(?m)^RUN .*groupadd\s+[^\n]*--gid\s+{gid}\b")
        self.assertRegex(dockerfile, rf"(?m)^RUN .*useradd\s+[^\n]*--uid\s+{uid}\b[^\n]*--gid\s+{gid}\b[^\n]*--create-home\b")
