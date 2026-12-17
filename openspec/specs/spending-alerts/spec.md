# spending-alerts

## Purpose

Flag charges worth a second look using the owner's own transaction history, and show every alert the owner has not marked fine — never hiding one, whatever Jev thinks.

## Requirements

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