# EU AI Act duties for operators

This page maps the EU AI Act (Regulation (EU) 2024/1689, as amended by Regulation (EU) 2026/1744) to what Sorana does and what is left to you. It is not legal advice. Whether and how the Act applies depends on your deployment, so check it with your own counsel.

Sorana is a component. Whoever builds a voice assistant from Sorana, an Agent and speech providers, and offers it to people, is usually the *provider* of that AI system under the Act. Whoever operates it is the *deployer*. In most self-hosted setups both are you. The articles below refer to the [consolidated text](https://eur-lex.europa.eu/eli/reg/2024/1689/2026-07-27/eng/html).

## Art. 50(1): telling people they are talking to an AI

AI systems that interact directly with people must be designed so that those people are informed that they are talking to an AI, unless this is obvious from the context. This has applied since 2 August 2026.

What Sorana gives you is an optional greeting notice, off by default, that plays as each Session starts:

```yaml
reactions:
  kinds:
    - id: notice.greeting
      variants:
        - language: en
          text: "Hi, you're talking to an AI assistant."
        - language: de
          text: "Hallo, Sie sprechen mit einem KI-Assistenten."
  notices:
    greeting: true
```

A text variant is synthesised once with the configured TTS and cached. A `file` variant plays a recording of your own. Your duties:

- turn the notice on, or disclose the AI in some other way the caller notices before the conversation, such as in the calling app or in the Agent's first Response;
- word it in the caller's language;
- keep it on for every channel through which people can reach the assistant.

## Art. 50(2): marking synthetic audio

Providers of AI systems that generate synthetic audio must make sure the output is marked in a machine-readable format and detectable as artificially generated. Sorana does not watermark the speech it plays. If this applies to your deployment, use a TTS provider that marks its output, or mark it yourself.

## Emotion inference

Sorana offers two levels of acoustic analysis, both off by default:

- **Prosody features** (`acoustic.prosody: true`) are pure-Go measurements of energy, pitch, pauses and speech rate, each relative to the caller's own baseline in the current Session. They are measurements, not emotion labels, and the baseline is dropped when the Session ends.
- **The emotion2vec+ model** infers emotion scores from the caller's voice. It runs only when `emotion2vec-plus-base` is in `models.enabled` and its licence is accepted under `models.accept_licenses`. Every Session where it runs announces the `emotion_inference` capability in `session.started`, so the Agent knows the scores exist and can disclose them. The scores are uncalibrated model outputs with a confidence value, never facts. Sorana never persists them.

An AI system that infers emotions from a person's voice is an *emotion recognition system* under the Act. If you enable emotion2vec+, or if your Agent infers emotions from the prosody features, the following articles apply.

### Art. 5(1)(f): where emotion inference is prohibited

Inferring the emotions of a person in the workplace or in education institutions is prohibited, except for medical or safety reasons. This has applied since 2 February 2025. Do not enable emotion inference for assistants used by employees at work or by students and staff in education, for example an internal help-desk line or a tutoring assistant, unless the medical or safety exception clearly applies.

### Art. 50(3): telling people about emotion recognition

Deployers of an emotion recognition system must inform the people exposed to it that it is operating, and must process their personal data in line with the GDPR. When emotion inference is on, your disclosure must say so too. For example, the greeting can say "I'm an AI assistant, and I pick up on the tone of your voice." Use `session.started`'s `emotion_inference` capability to keep what the Agent tells the caller in line with what the Session actually does.

### Annex III: high-risk classification

Annex III, point 1(c), lists AI systems intended to be used for emotion recognition as high-risk, insofar as their use is permitted. The obligations for Annex III high-risk systems apply from 2 December 2027 (Art. 113(c)(i), as amended). They include risk management, data governance, technical documentation, logging, transparency to deployers, human oversight, accuracy and robustness, a conformity assessment and registration, plus a fundamental-rights impact assessment for some deployers.

An assistant built with emotion inference turned on may fall under these obligations. Sorana provides none of the required documentation or conformity assessment. If you cannot take on those obligations, leave emotion2vec+ disabled and do not derive emotion labels from the prosody features. A Session without emotion inference is not an emotion recognition system because of Sorana.

## Checklist

- [ ] The AI is disclosed to callers, for example with `reactions.notices.greeting`.
- [ ] Synthetic audio is marked if Art. 50(2) applies to you.
- [ ] Emotion inference is off, or:
  - [ ] it is not used in the workplace or in education (Art. 5(1)(f));
  - [ ] callers are told about it (Art. 50(3));
  - [ ] you have assessed the Annex III high-risk obligations that apply from 2 December 2027.
- [ ] Your privacy notice describes the data flows that the daemon logs at startup (see [Trust boundaries](trust-boundaries.md)).
