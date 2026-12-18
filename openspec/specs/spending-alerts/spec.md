# spending-alerts

## Purpose

Flag charges worth a second look using the owner's own transaction history, and show every alert the owner has not marked fine — never hiding one, whatever Jev thinks.

## Requirements

### Requirement: Configured home state

When `JEV_HOME_LOCATION` names a US state at its end (full name or 2-letter code, any case, e.g. `Denver, Colorado` or `Denver, CO`), that state is home for away detection, merchant-place questions and alert triage, Jev or no Jev. When it is unset or names no state, home is guessed from the charges, and the guess is only used when at least 5 charges in the last 90 days name that state; otherwise home is unknown and the away detector is off. An away alert says "home is" for the configured state and "home looks like" for a guess.

#### Scenario: The configured state overrides the guess

- **WHEN** `JEV_HOME_LOCATION` is set to `Denver, CO` and most located charges are in another state
- **THEN** charges outside Colorado are the away alerts

#### Scenario: A guess with too few charges

- **WHEN** `JEV_HOME_LOCATION` names no state and fewer than 5 charges in the last 90 days name any one state
- **THEN** home is unknown and no away alert fires

### Requirement: Every open alert is listed and counted

An alert stays in the API response, the alert list, the alert count and the Overview line until the owner marks it fine, regardless of any Jev verdict on it.

#### Scenario: Jev calls a charge normal

- **WHEN** Jev judges a charge alert normal, even with confidence at or above `JEV_MIN_CONFIDENCE`
- **THEN** the alert is returned by the alerts API with its verdict, and the response carries no checked flag
- **AND** the web app lists and counts it with the other alerts

### Requirement: Order of open alerts

Open alerts are ordered newest first, with alerts Jev called normal after the rest. The Overview line names an alert Jev did not call normal when one exists.

#### Scenario: A normal-verdict alert is newer than a suspicious one

- **WHEN** one charge alert carries a confident normal verdict and an older one is judged suspicious
- **THEN** the suspicious alert is listed before the normal one