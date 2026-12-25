import json
import os
import sys
import tempfile
import unittest
from datetime import date, datetime, timezone
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import ingest_triage_web
import prio
import profile

NOW = datetime(2026, 12, 2, 12, tzinfo=timezone.utc)
TODAY = date(2026, 12, 2)
SVG = "data:image/svg+xml;base64,PHN2Zy8+"
PNG = "data:image/png;base64,iVBORw0KGgo="
ACCOUNTS = {"acme.slack.com": "Acme", "alex@acme.example": "Acme", "whatsapp": "Personal"}


class ProfileCase(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.folder = folder.name
        self.path = os.path.join(folder.name, "rank-profile.json")
        self.configure({})
        env = mock.patch.dict(os.environ, {"TRIAGE_RANK_PROFILE": self.path})
        env.start()
        self.addCleanup(env.stop)

    def configure(self, data):
        with open(self.path, "w") as handle:
            json.dump(data, handle)


class ProfileFieldsTest(ProfileCase):
    def test_both_fields_default_to_empty(self):
        self.assertEqual(profile.account_tags(), {})
        self.assertEqual(profile.tag_badges(), {})

    def test_account_tags_lowercases_accounts_and_drops_empty_tags(self):
        self.configure({"account_tags": {" Alex@Acme.example ": " Acme ", "beta.slack.com": " ", "x": None, "": "Beta"}})
        self.assertEqual(profile.account_tags(), {"alex@acme.example": "Acme"})

    def test_valid_colors_and_image_data_uris_are_kept(self):
        badges = {"Acme": {"bg": "#112233", "fg": "#fff", "icon": SVG}, "Beta": {"bg": "#AABBCCDD", "icon": PNG}}
        self.configure({"tag_badges": badges})
        self.assertEqual(profile.tag_badges(), badges)

    def test_unsafe_icons_are_stripped(self):
        for icon in ("javascript:alert(1)", "https://acme.example/logo.png", "data:text/html;base64,PHN2Zy8+", 7):
            with self.subTest(icon=icon):
                self.configure({"tag_badges": {"Acme": {"bg": "#112233", "icon": icon}}})
                self.assertEqual(profile.tag_badges(), {"Acme": {"bg": "#112233"}})

    def test_invalid_colors_are_stripped(self):
        for color in ("red", "#12", "#112233445", "#ggg", "#fff;x", "#fff\n", 112233):
            with self.subTest(color=color):
                self.configure({"tag_badges": {"Acme": {"bg": color, "fg": "#fff", "label": "x"}}})
                self.assertEqual(profile.tag_badges(), {"Acme": {"fg": "#fff"}})

    def test_malformed_fields_and_empty_badges_are_dropped(self):
        self.configure({"account_tags": ["Acme"], "tag_badges": ["Acme"]})
        self.assertEqual(profile.account_tags(), {})
        self.assertEqual(profile.tag_badges(), {})
        self.configure({"tag_badges": {"Acme": {"bg": "red"}, "Beta": "#fff"}})
        self.assertEqual(profile.tag_badges(), {})


class ResolveTagTest(ProfileCase):
    def test_generic_tags_become_the_mapped_tag(self):
        for source, account in (("slack", "acme.slack.com"), ("mail", "Alex@Acme.example")):
            for raw in ("Other", "Tools", "", None):
                with self.subTest(account=account, raw=raw):
                    self.assertEqual(prio.resolve_tag(raw, {"source": source, "account": account}, ACCOUNTS), "Acme")

    def test_specific_tag_is_kept(self):
        self.assertEqual(prio.resolve_tag("Bookkeeping", {"source": "mail", "account": "alex@acme.example"}, ACCOUNTS), "Bookkeeping")

    def test_whatsapp_keeps_tools_but_maps_other(self):
        row = {"source": "whatsapp", "account": "whatsapp"}
        self.assertEqual(prio.resolve_tag("Tools", row, ACCOUNTS), "Tools")
        self.assertEqual(prio.resolve_tag("Other", row, ACCOUNTS), "Personal")

    def test_unmapped_account_keeps_its_tag(self):
        for account in ("beta.slack.com", None):
            with self.subTest(account=account):
                self.assertEqual(prio.resolve_tag("Tools", {"source": "slack", "account": account}, ACCOUNTS), "Tools")

    def test_map_comes_from_the_profile_unless_given(self):
        self.configure({"account_tags": ACCOUNTS})
        row = {"source": "slack", "account": "acme.slack.com"}
        self.assertEqual(prio.resolve_tag("Other", row), "Acme")
        self.assertEqual(prio.resolve_tag("Other", row, {}), "Other")

    def test_build_applies_the_profile_map(self):
        self.configure({"account_tags": ACCOUNTS})
        row = {"id": 0, "source": "slack", "account": "acme.slack.com", "thread_id": "C1-1", "subject": "acme",
               "from": "Pat", "text": "hello", "last_message_at": "2026-12-02T10:00:00Z", "turn": "me"}
        out = prio.build([row], {0: {"u": 1, "i": 1, "act": 0.6, "tag": "Tools"}}, NOW, TODAY)
        self.assertEqual([r["tag"] for r in out], ["Acme"])


class PayloadTest(ProfileCase):
    def setUp(self):
        super().setUp()
        with open(os.path.join(self.folder, "ranked.json"), "w") as handle:
            json.dump({"items": []}, handle)

    def test_configured_fields_are_sent(self):
        self.configure({"account_tags": {"Acme.slack.com": "Acme"}, "tag_badges": {"Acme": {"bg": "#112233", "icon": SVG}}})
        out = ingest_triage_web.payload(self.folder)
        self.assertEqual(out["account_tags"], {"acme.slack.com": "Acme"})
        self.assertEqual(out["tag_badges"], {"Acme": {"bg": "#112233", "icon": SVG}})

    def test_empty_fields_are_omitted(self):
        for data in ({}, {"account_tags": {}, "tag_badges": {"Acme": {"bg": "red"}}}):
            with self.subTest(data=data):
                self.configure(data)
                self.assertEqual(set(ingest_triage_web.payload(self.folder)), {"actions", "items", "run", "sources", "todos", "topics"})


if __name__ == "__main__":
    unittest.main()
