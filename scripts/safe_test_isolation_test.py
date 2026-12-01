import importlib.util
import os
import pathlib
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('safe_test_isolation', pathlib.Path(__file__).with_name('safe_test_isolation.py'))
isolation = importlib.util.module_from_spec(spec)
spec.loader.exec_module(isolation)


class MaskInventoryTest(unittest.TestCase):
    def test_launcher_does_not_walk_the_filesystem(self):
        with tempfile.TemporaryDirectory() as directory:
            path = pathlib.Path(directory) / 'launcher'
            isolation.write_launcher(path)
            self.assertNotIn('os.walk(', path.read_text())

    def test_inventory_includes_alternate_hardlinks_and_named_symlinks(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            (root/'docker').write_text('fixture')
            os.link(root/'docker', root/'alternate')
            (root/'curl').symlink_to('docker')
            with self.assertRaisesRegex(ValueError, 'share identity'):
                isolation.discover_masks([root])
            (root/'curl').unlink()
            (root/'nested').mkdir(); (root/'nested'/'docker').symlink_to('../docker')
            masks, required, directories = isolation.discover_masks([root])
            self.assertEqual({entry[0] for entry in masks}, {str(root/'docker'), str(root/'alternate')})
            self.assertEqual({entry[0] for entry in required}, {str(root/'docker'), str(root/'nested'/'docker')})
            self.assertEqual({entry[0] for entry in directories}, {str(root), str(root/'nested')})

    def test_inventory_masks_single_link_executable_through_each_root(self):
        with tempfile.TemporaryDirectory() as directory:
            parent = pathlib.Path(directory); root = parent/'root'; root.mkdir()
            (root/'realtool').write_text('fixture'); (root/'docker').symlink_to('realtool')
            alias = parent/'alias'; alias.symlink_to(root, target_is_directory=True)
            masks, _, _ = isolation.discover_masks([root, alias])
            self.assertEqual({entry[0] for entry in masks}, {str(root/'realtool'), str(alias/'realtool')})


if __name__ == '__main__':
    unittest.main()
