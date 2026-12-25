import re

import meeting_notes

BRAND_DOMAINS = {
    "aws": (r"\b(?:aws|amazon web services)\b", ("amazon.com", "amazonaws.com", "amazon.de", "amazon.co.uk")),
    "google": (r"\b(?:google cloud|google ads|google workspace|google billing|google payments)\b",
               ("google.com", "googlemail.com", "withgoogle.com", "youtube.com")),
    "cloudflare": (r"\bcloudflare\b", ("cloudflare.com",)),
    "stripe": (r"\bstripe\b", ("stripe.com",)),
    "paypal": (r"\bpaypal\b", ("paypal.com", "paypal.de")),
    "apple": (r"\b(?:apple id|icloud|apple billing|apple support)\b", ("apple.com", "icloud.com")),
    "microsoft": (r"\b(?:microsoft 365|office 365|microsoft account|azure billing)\b",
                  ("microsoft.com", "microsoftonline.com", "live.com", "outlook.com")),
    "meta": (r"\b(?:meta business|meta ads|facebook business|instagram support)\b",
             ("meta.com", "facebookmail.com", "facebook.com", "instagram.com", "fb.com")),
    "github": (r"\bgithub\b", ("github.com",)),
    "docusign": (r"\bdocusign\b", ("docusign.com", "docusign.net")),
    "wise": (r"\bwise(?:\.com)?\b", ("wise.com", "transferwise.com")),
    "dhl": (r"\bdhl\b", ("dhl.com", "dhl.de")),
}
BRANDS = tuple((re.compile(pattern, re.I), roots) for pattern, roots in BRAND_DOMAINS.values())
THREAT_PATTERN = re.compile(
    r"\b(?:account suspension|scheduled for suspension|at risk of suspension|account suspended|overdue|action required|"
    r"verify your account|confirm your account|payment failed|past due|unusual sign[- ]?in|locked|deactivat\w+|"
    r"reactivat\w+|billing issue)\b", re.I)
REPLY_OR_FORWARD = re.compile(r"^\s*(?:re|fwd|fw|aw|wg)\s*:", re.I)
ADDRESS_DOMAIN = re.compile(r"[^\s<>@]+@([a-z0-9.-]+)", re.I)
CONSUMER_DOMAINS = {"gmail.com", "googlemail.com", "me.com", "icloud.com", "outlook.com", "hotmail.com"}


def sender_domain(sender):
    text = str(sender or "")
    if "<" in text:
        text = text.rsplit("<", 1)[1]
    match = ADDRESS_DOMAIN.search(text)
    return match.group(1).lower().strip(".") if match else ""


def display_name(sender):
    name, bracket, _ = str(sender or "").rpartition("<")
    return name if bracket else ""


def domain_matches(domain, allowed_roots):
    return any(domain == root or domain.endswith("." + root) for root in allowed_roots)


def company_domains(emails):
    return {sender_domain(email) for email in emails} - CONSUMER_DOMAINS - {""}


def is_brand_phishing(sender, subject, snippet="", message_count=1, own_domains=None):
    domain = sender_domain(sender)
    if not domain:
        return False
    if message_count is not None and int(message_count) > 1:
        return False
    if REPLY_OR_FORWARD.match(str(subject or "")):
        return False
    if domain_matches(domain, own_domains or ()):
        return False
    name = display_name(sender)
    text = f"{subject or ''} {snippet or ''}"
    threat = THREAT_PATTERN.search(text)
    return any(not domain_matches(domain, roots) and bool(brand.search(name) or (threat and brand.search(text)))
               for brand, roots in BRANDS)


def phishing_answers():
    return dict(meeting_notes.ignored_answers(),
                category={"value": "newsletter_promo", "probs": {"newsletter_promo": 1.0}})
