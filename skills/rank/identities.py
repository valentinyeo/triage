import json
import os

import profile

HERE = os.path.dirname(os.path.abspath(__file__))


def accounts():
    found = profile.accounts()
    if found:
        return found
    fallback = os.path.join(HERE, "accounts.json")
    if os.path.isfile(fallback):
        with open(fallback) as handle:
            return list(json.load(handle))
    return []


def my_emails():
    return set(accounts())
