import os
from pathlib import Path
import unittest

import worker


class ChecklistTests(unittest.TestCase):
    def test_spec_and_escaping(self):
        doc = Path(__file__).with_name("SPEC.md").read_text()
        spec = worker.read_spec(doc.replace("Review the release notes", "<img>"))
        markup = worker.render(spec)
        self.assertIn("&lt;img&gt;", markup)
        self.assertEqual(markup.count('type="checkbox"'), 3)

    def test_ambiguous_checklists_rejected(self):
        doc = '```json\n{"title":"Checklist","items":["Same","Same"]}\n```'
        for invalid in (doc, doc + "\n" + doc):
            with self.assertRaises(ValueError):
                worker.read_spec(invalid)

    @unittest.skipUnless(os.getenv("CHROMIUM_PATH"), "requires Chromium and Playwright")
    def test_rejects_page_with_broken_progress(self):
        spec = {"title": "Checkout", "items": ["Build", "Verify"]}
        broken = worker.render(spec).replace("'change'", "'unused'")
        with self.assertRaises(AssertionError):
            worker.verify_browser(spec, broken, "a-test-token-long-enough")

    @unittest.skipUnless(os.getenv("CHROMIUM_PATH"), "requires Chromium and Playwright")
    def test_authenticated_browser(self):
        spec = {"title": "Checkout", "items": ["Build", "Verify"]}
        result = worker.verify_browser(spec, worker.render(spec), "a-test-token-long-enough")
        self.assertEqual(result["items_checked"], 2)
        self.assertEqual(result["anonymous"], 401)
        self.assertEqual(result["authorized"], 200)


if __name__ == "__main__":
    unittest.main()
