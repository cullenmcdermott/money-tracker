# Money Tracker

A self-hosted personal finance dashboard: one household's checking, credit card, investment and loan accounts in one place. Accounts sync through [SimpleFIN Bridge](https://beta-bridge.simplefin.org), everything is stored in your own Postgres, and you sign in with your own OIDC provider. Built to replace Monarch Money for a single household.

![Overview: a month of income flowing to spending categories and savings](docs/screenshots/overview.jpg)

- **Overview** shows where a month's or year's income went, plus net worth and cash flow for the 12 months ending there.
- **Spending** compares each category with its six-month average, and **Recurring** finds subscriptions, bills and paychecks from the history: what's coming up this week, what's new or went up, and bills that vary month to month. Mark a charge cancelled (it comes back flagged if it bills again) or not recurring.
- **Investments** splits each account's growth into what you added, dividends and market change.
- **Review** suggests categories from your own history and keyword rules. An optional AI fallback ([TypeSafe Jev](https://docs.typesafe.ai)) is off unless you add a key.
- Transfers between your own accounts are paired and kept out of income and spending. Nightly backups can be restored from the UI.

| | |
| --- | --- |
| ![Spending by category](docs/screenshots/spending.jpg) | ![Recurring charges](docs/screenshots/recurring.jpg) |
| ![Investments](docs/screenshots/investments.jpg) | ![Review suggestions](docs/screenshots/review.jpg) |

The screenshots use invented data from `scripts/demo_seed.py`.

## Quick start

### Try it locally

You need Go, Node, Postgres 17 and [just](https://just.systems). `nix develop` provides all four (or `direnv allow`, which loads it whenever you enter the folder).

```sh
just demo
```

This starts a local Postgres in `data/pg`, loads SimpleFIN's public demo accounts into a separate `money_demo` database and opens the app at http://localhost:5188 with sign-in turned off. No secrets are needed.

### Run it for real

The image is `ghcr.io/cullenmcdermott/money-tracker` (amd64 and arm64, runs as uid 65532). It needs Postgres, a SimpleFIN access URL and an OIDC client:

```sh
docker run -p 8080:8080 -v money-data:/data \
  -e DATABASE_URL='postgres://money:...@db:5432/money' \
  -e SIMPLEFIN_ACCESS_URL='https://user:pass@beta-bridge.simplefin.org/simplefin' \
  -e OIDC_ISSUER=https://id.example.com -e OIDC_CLIENT_ID=money-tracker -e OIDC_CLIENT_SECRET=... \
  -e OIDC_REDIRECT_URL=https://money.example.com/auth/callback -e OIDC_ALLOWED_GROUPS=money \
  -e SESSION_SECRET=... \
  ghcr.io/cullenmcdermott/money-tracker:0.1.2
```

1. Get the access URL by [claiming a SimpleFIN setup token](#simplefin).
2. Create the OIDC client as described in [Sign-in](#sign-in), and generate `SESSION_SECRET` once with `openssl rand -base64 32`.
3. Open the app. The first sync runs within the hour, or click **Sync now** in Settings. SimpleFIN returns about 90 days of history; to bring older history from Monarch, see [Importing from Monarch](#importing-from-monarch).

Put a TLS-terminating proxy in front of it. The Kubernetes manifests this app runs on (CNPG Postgres, External Secrets, Traefik) live in the homelab repo.

### Develop

| Command | What it does |
| --- | --- |
| `just bootstrap` | First-time setup. It claims your SimpleFIN token, generates `SESSION_SECRET` and collects the OIDC details and an optional Jev key. It stores them as fields of one 1Password item and writes `.env.op` / `.env.op.auth`, which hold only `op://` references. It never prints a secret. |
| `just dev-op` | Hot-reload dev against your real data, with secrets injected by `op run` and sign-in off. http://localhost:5188 |
| `just local` | The production build with real sign-in at http://127.0.0.1:8188. Add `http://127.0.0.1:8188/auth/callback` to the OIDC client first. |
| `just dev` | Plain dev. It reads `SIMPLEFIN_ACCESS_URL` from `.env` if set. |
| `just test` | `go vet` and the tests, against a throwaway Postgres on port 5434. |

Sign-in can only be turned off (`AUTH_DISABLED=true`) when the server listens on a loopback address and no OIDC issuer is set. Even then it answers only requests addressed to `localhost`.

## SimpleFIN

The app reads one long-lived access URL (`https://user:pass@host/path`) from `SIMPLEFIN_ACCESS_URL`. It is checked at startup, never logged, and never stored in the database, and there is nowhere in the UI to paste it.

1. Create a setup token in your [SimpleFIN Bridge](https://beta-bridge.simplefin.org) account.
2. Redeem it once and keep the output, because a token can only be claimed once:
   ```sh
   pbpaste | just simplefin-claim
   # or with the image:
   pbpaste | docker run --rm -i ghcr.io/cullenmcdermott/money-tracker simplefin-claim
   ```
   The token is read from stdin, which keeps it out of shell history and `ps`, and only the access URL is printed.
3. Give it to the app as `SIMPLEFIN_ACCESS_URL`.

The server checks once an hour, at a random minute. It syncs when the last successful sync is more than 23 hours old and no request has gone to SimpleFIN in the past 4 hours. **Sync now** in Settings syncs immediately. Each sync re-reads the 44 days before the last sync, and further back to the oldest transaction still pending (up to 89 days), so late-posting transactions, like brokerage sales that stay pending for weeks, are picked up.

## Sign-in

The app signs in with OIDC. It was built for [Pocket ID](https://pocket-id.org), but any provider with discovery and PKCE works. It uses the authorization code flow with PKCE, state and nonce. The session is an encrypted cookie valid for 30 days, and nothing is stored server-side. Every route except `/api/health` and `/auth/*` requires a session, including the page itself.

1. In your provider, create an OIDC client with callback URL `<base>/auth/callback`. Optionally add `<base>/auth/signed-out` as the logout callback.
2. Create a group (e.g. `money`), add the people who should get in, and restrict the client to it.
3. Set `OIDC_ISSUER`, `OIDC_CLIENT_ID`, `OIDC_CLIENT_SECRET` (leave it out for a public client), `OIDC_REDIRECT_URL`, `SESSION_SECRET` and `OIDC_ALLOWED_GROUPS=money`.

`OIDC_ALLOWED_EMAILS` also works. Groups are safer, because in some providers users can change their own email. Anyone not allowed gets a 403 page. Rotating `SESSION_SECRET` signs everyone out.

## Reading it from an LLM (MCP)

`money-tracker mcp <url>` is a local MCP server with one read-only tool, `get`, that reads the JSON API (`/api/accounts`, `/api/transactions?month=2026-09`, `/api/summary/categories`, and so on; the tool description lists them). For Claude Code:

```sh
claude mcp add money -- money-tracker mcp https://money.example.com
# or: go run . mcp https://money.example.com   (from a checkout)
```

The first call opens `<url>/mcp/login` in your browser and signs in as usual. The app then sends a token back to the MCP server on `127.0.0.1`. The token works only for `GET` of the documented API paths and expires with the browser session it came from. It is cached in your user config directory (`money-tracker/mcp-token.json`), but deleting that file only signs out that machine: the token itself stays valid until it expires or `SESSION_SECRET` changes. Against `just dev` (sign-in off), no sign-in is needed.

### Serve it over HTTP for a chat gateway

Set `MCP_ADDR` (e.g. `:8081`) and the app also listens there with the MCP server over streamable HTTP: `POST /mcp` only, no browser session. This port has **no sign-in of its own** — the gateway authenticates the owner and a network policy keeps everyone else out — so `MCP_TOKEN` is required and the app refuses to start `MCP_ADDR` without it; every request must carry `Authorization: Bearer <MCP_TOKEN>` (compared in constant time). `MCP_ORIGIN` (comma-separated) optionally allows the gateway's `Origin` header; without it, any request with an `Origin` header is refused. Reads are read-only, like the stdio server: the same documented API paths and the same size cap. The main port never serves `/mcp`.

## Alerts

After each sync the app looks for charges worth a second look, using only your own history. Nothing is sent outside the app; open alerts show as one line on the Overview and in full under Transactions → Alerts.

- **New merchant:** the first charge from a merchant, $250 or more.
- **Unusual amount:** at least 3× the merchant's largest earlier charge and $50 more.
- **Possible test charge:** a charge under $5 at a new merchant, followed within 3 days by a new-merchant charge of $250 or more on the same account.
- **Possible duplicate:** same merchant, amount and account on the same day, $20 or more.
- **Away from home:** a charge whose description ends in a state other than your usual one, with no other charges there within 3 days. It waits 2 days for others to post first.
- **Spending running high:** from the 7th of the month, a category's month to date is at least 1.25× the same days of the last 3 months, and $100 more.

Only charges from the last 14 days are checked, and new-merchant, amount and test-charge alerts wait until an account has 60 days of history. **Looks fine** removes one for good (for an away alert, it also remembers that merchant as based elsewhere); **Undo** brings it back. With Jev on, each charge alert also gets a verdict (normal, unusual or suspicious). Nothing is hidden: alerts Jev called normal stay listed and counted, after the others and newest first, and the Overview line names one Jev did not call normal when there is one.

## Smart suggestions (Jev, optional)

Set `JEV_API_KEY` to let Jev answer what your own history and keyword rules can't. It is off by default. After each successful sync, Jev is asked about the new merchants the local rules can't place; opening Review only reads the saved answers, so it never waits on Jev. **Ask Jev again** forgets the saved answers of merchants you haven't categorized yet and asks again in the background — new suggestions appear in a few minutes. Answers are saved per merchant, and those below `JEV_MIN_CONFIDENCE` are shown as low-confidence guesses. Settings shows the token usage and estimated cost.

Requests are batched, up to 20 questions each. Exactly what is sent:

- For merchants with no local suggestion: the display name, up to 3 bank descriptions, the typical amount and whether it's income or spending. The category names and their descriptions go with every merchant question.
- How often each merchant charges, and `JEV_HOME_LOCATION` if set.
- Up to 3 merchants you already categorized per category, as examples.
- For accounts whose type is uncertain: the institution, account name, and whether the balance is positive, negative or zero.
- For merchants in an alert whose descriptions name a place: the display name and up to 3 bank descriptions, to ask whether that place is just the company's base.
- For each new charge alert: its bank description, amount, reasons, whether it was on a credit card or bank account, your top 5 spending categories of the last 90 days, your usual state, and `JEV_HOME_LOCATION` if set.

Numbers in every bank description sent are masked: each run of 4 or more digits, and card masks such as `****1234` or `XXXX1234`, becomes a single `#`; descriptions identical after masking are dropped.

Never sent: balances, amounts for accounts, transaction ids or dates. Errors and timeouts are logged without the key and never break suggestions or sync.

## Plan

The Plan page projects the money in your cash and investment accounts year by year, in today's dollars, to see whether it lasts and what retirement age works. It asks only for your birth year. Everything else starts from your data:

- **Take-home pay and spending:** the monthly average of your last 12 complete months of cash flow (fewer if that's all there is, and the page says how many). Pay is listed by source, so you can untick pay that won't keep coming; a source with nothing in the last 3 months starts unticked. Interest paid into a deposit account (by its merchant or its description) is left out of pay: it sets that account's growth instead, so it isn't counted twice. If it works out to more than 6% a year of the account's average balance, it isn't that account's own interest (a dividend from an unconnected brokerage, say) and stays in pay.
- **Stock pay:** RSU and ESPP share sales over those months, after the shares held back for tax. It comes in while you work, either only until the unvested stock (the Investments page's total at 65% after tax) is paid out, or until you retire if new grants keep coming, which you pick. Vests and ESPP purchases are told apart by the $0 deposit each sale follows, not by the account's name: in an account that has had both, a sale belongs to a deposit in the 7 days up to it, and is left for you to place when there is none or both.
- **Balances:** each account's current balance. Checking, savings and investment accounts are in; cards, loans and property are out unless you include them. This year's months behind you are already in the balances, so only the rest of the year is projected.
- **Added a year:** each investment account's money from outside your own accounts over those months, like 401(k) payroll contributions. Left out: stock sales (they're stock pay), moves between your own accounts (journals, Roth conversions, withdrawals and transfers, already part of what's left over or not new money), moves between a cash account and an investment account for the exact opposite amount up to 10 days apart that weren't matched as a transfer (left out of pay, spending and contributions alike, so they count once; the page shows the total), and share sales that follow neither an RSU vest nor an ESPP purchase in the same account, which the page lists for you to place.
- **Where what's left over goes:** the investment account most of the money moved out of your checking went to, or extra savings growing 2% a year when there is none.
- **Kind and growth:** guessed from the account's name (Roth; 401(k), 403(b), IRA, HSA and the like as pre-tax; other investments as taxable; deposit accounts as cash). Investments grow at the plan's growth, 6% a year by default; a cash account grows at the rate of the interest it paid on its average balance over those months, or 2% for a savings account with no interest in the data, 0% otherwise.

The page's "Where the numbers come from" section shows all of this, and what was left out and why.

What the data can't know has a default you can change: retirement at 65; spending in retirement at 100% of today's; health insurance of $15,000 a year while retired before 65 (about what a couple pays unsubsidized on the marketplace) and health costs of $6,500 a year from 65; a mortgage's principal and interest leaving your spending after its last payment (none by default); Social Security of $2,000 a month at 67 until you put in your own figure from ssa.gov/myaccount; 6% investment growth, 3% inflation, a plan to 95. ssa.gov's figure assumes you keep earning until you claim, so the plan lowers it for fewer working years (from 22, through the 2026 benefit formula) and then for the age it starts: 70% of it at 62, 124% at 70. Shortfalls are withdrawn from extra savings, then cash, taxable, pre-tax and Roth accounts, with flat taxes (15%, 20%, 0%) and a 10% penalty on pre-tax and Roth withdrawals before 59½ (65 for an HSA). A taxable withdrawal is taxed on its gain share alone: where the synced holdings carry a cost basis, the share above it, with the basis growing by contributions and the surplus and falling with each withdrawal; an account whose brokerage sent no cost keeps Monarch's assumption that 80% of it is gains.

Besides the steady line, the plan runs over 5,000 possible markets, with a yearly swing worked out from the included accounts' holdings (18% for stock, US and international, 6% for bonds, 0% for cash, weighted by value, and unclassified holdings counted as stock) around each account's growth, and says in what share of them the money lasts to the end; the chart also shows the market one in ten ends up below each year. Every path has its own fixed seed, so the same inputs give the same answer every time, and a change moves the result only by what changed.

Every number can be changed. A change is a what-if: the chart shows it next to a dashed line for your data alone, and nothing is saved until you keep it. You can add one-time expenses or income and yearly changes (college years, a car loan paid off). Goals track money set aside for something against the balances of the accounts you link to them, with the saving needed each month and your pace over the last 6 months.

It is a direction, not a prediction: no tax brackets, Roth conversions or required withdrawals, and one household's money as one.

## Holdings and allocation

For brokerages that send holdings through SimpleFIN, the Investments page lists each account's latest positions with their value and, where the brokerage sends a cost basis, the unrealized gain. A cost of zero or none counts as unknown (money market funds often report zero), and those positions are left out of the gain with their value noted. Unvested stock awards (zero shares with a value, described as restricted stock or RSUs) are listed apart as an estimate and left out of net worth, gains and allocation.

Allocation splits holdings into US stock, international stock, bonds, cash and other. A split comes from, in order: one you set on the Investments page; a money market fund (cash); or a lookup of the fund's latest SEC N-PORT filing, refreshed every 120 days. A company's own stock counts as 100% US stock until you override it. Funds that don't file with the SEC, like most 401(k) collective trusts, stay unclassified until you set a split. A split you set doesn't follow a target-date fund's glide path.

SEC lookups are off unless `SEC_USER_AGENT` is set to your name and email, which the SEC requires of every client. Then, after each sync, the app downloads the SEC's public ticker lists (once a day) and the filings of held funds with no recent split. Only fund tickers and series ids are sent, at most 5 requests a second. Lookups tell the SEC which funds someone holds, which is why they are opt-in.

## Live prices

The Investments page's **Live** chart prices today's holdings minute by minute (1D), every 5 minutes (5D), hourly (1M) or daily and longer, from Yahoo Finance's public chart endpoint (no key; unofficial, delayed up to 15 minutes). Group it by account, holding or asset class, switch between dollars and percent, compare with any ticker (in percent), and drag across it to zoom; it shows the change, high and low, largest drop and, for daily bars, the best and worst day.

Mutual funds price once a day, so during the day an index fund follows its ETF share class (VFIAX follows VOO, VTIAX follows VXUS, …), scaled from its latest price. A fund with no public ticker follows VOO if its name says it tracks the S&P 500; anything else, and money market funds, stays at its last synced value, and the chart says which. Longer ranges use today's share counts throughout: they show how today's portfolio did, not past balances.

## Invest a deposit

**Invest a deposit** on the Investments page splits an amount you're adding to an account across its funds, moving them toward a target balance: the funds furthest below their target are filled first, and nothing is sold. Money market funds are left out as cash. The targets come from one of:

- **Match my purchases** (the default): each fund's share of what you bought in that account over the last 3 to 36 months. A buy is a negative row named after the fund, matched to a holding by the words in its name; a reinvested dividend (the same name with a matching positive row that day) isn't a buy. With no buys in the window, the targets follow what each fund is worth.
- **My percentages:** whole percentages per fund, typed into the Target column with **Edit targets**; the buys update as you type and Save keeps them.
- **By asset class:** US stock, international stock and bonds. Each fund counts toward its largest class from [Holdings and allocation](#holdings-and-allocation), and funds in one class keep the mix you buy them in.

Funds you hold but no longer buy can be ignored. Each buy amount has a Copy button for pasting into your brokerage.

## Backups

Every night at `BACKUP_TIME`, and on demand from Settings, the server writes `BACKUP_DIR/money-YYYYMMDDTHHMMSSZ.tar.gz`. It contains a consistent CSV dump of every table and a manifest with the schema version. Only the newest `BACKUP_KEEP` are kept, and Settings warns if the last good backup is more than 36 hours old.

**Restore** replaces all data. Use Settings → Backups → **Restore** (or **Upload and restore**), or the CLI:

```sh
money-tracker restore data/backups/money-20260929T030000Z.tar.gz --yes
```

Before touching anything, a restore checks that the archive is valid and from the same schema version. It then takes a `-pre-restore` safety backup and reloads everything in one transaction, so a failure changes nothing. Backups hold all your financial data, so protect `BACKUP_DIR`.

## Importing from Monarch

Export transactions and balances from Monarch, then:

```sh
money-tracker import-monarch --transactions Transactions.csv --balances Balances.csv [--dry-run]
```

- Monarch accounts are matched to SimpleFIN accounts by their last digits, or else by name.
- Transactions are only imported from before each account's first SimpleFIN transaction.
- Monarch categories are mapped onto this app's.
- Re-running updates rows instead of duplicating them, and never overwrites a category you chose since.

## Importing statements

For history older than SimpleFIN's and Monarch's, download your banks' PDF statements and:

```sh
money-tracker import-statements [--account <account id or last digits>] [--dry-run] statements/*.pdf
```

- It needs poppler's `pdftotext` (in the Nix dev shell; set `PDFTOTEXT` to point elsewhere). Chase and USAA card statements, USAA checking and savings statements (both layouts) and Vanguard brokerage statements are read.
- A bank or card statement is imported only when its transactions add up from its opening to its closing balance; one that doesn't is listed and skipped. Investment statements can't be checked that way, so their activity and closing value are taken as read.
- Each statement's closing balance is added to the account's balance history on dates that have none.
- Accounts are matched by the statement's last 4 digits. A card whose number changed over the years needs `--account`, with the account's current last digits or its id.
- Transactions are only imported from before each account's other history (SimpleFIN or Monarch), skipping any that history already has. Re-running it adds nothing new.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `DATABASE_URL` | required | Postgres connection string. Migrations run at startup. |
| `ADDR` | `:8080` | Listen address. |
| `SIMPLEFIN_ACCESS_URL` | unset | Without it, nothing syncs. |
| `OIDC_*`, `SESSION_SECRET` | required | See [Sign-in](#sign-in). |
| `BACKUP_DIR` | `data/backups` (`/data/backups` in the image) | Must be writable by uid 65532 in the container. |
| `BACKUP_KEEP` | `14` | |
| `BACKUP_TIME` | `03:00` | `HH:MM` in the server's time zone: it follows `TZ` (UTC when `TZ` is unset). The binary carries its own zone data, so `TZ` works in the image. |
| `BACKUP_MAX_UPLOAD` | `1073741824` | Largest restore upload, in bytes. |
| `ASSESSOR_URL` | unset | A county assessor's public ArcGIS parcel layer query endpoint (`…/FeatureServer/<layer>/query`). Turns on daily home value refresh for property accounts imported with `import-monarch --property`. |
| `ASSESSOR_FIELDS` | `PARCEL,TOTALVALUE,PROPYEAR` | That layer's parcel number, total assessed value and tax year fields, comma-separated. |
| `JEV_API_KEY` | unset | Turns Jev on. |
| `JEV_HOME_LOCATION` | unset | For example `Denver, Colorado`. Sets the home state for away alerts and lets Jev tell trips from local spending; works with or without `JEV_API_KEY`. |
| `JEV_MIN_CONFIDENCE` | `0.5` | |
| `JEV_MODEL`, `JEV_URL` | `jev-latest`, TypeSafe's endpoint | |
| `JEV_PRICE_INPUT_PER_MTOK`, `JEV_PRICE_OUTPUT_PER_MTOK` | `0.042`, `0` | Used for the cost estimate in Settings. |
| `SEC_USER_AGENT` | unset | Your name and email, e.g. `Jane Doe jane@example.com`. Turns on SEC fund lookups (see [Holdings and allocation](#holdings-and-allocation)). |

## Releases

CI runs on [Depot CI](https://depot.dev/docs/ci/overview) (`.depot/workflows/ci.yml`). Everything is built by `flake.nix`: every PR and push runs vet and the tests (`nix flake check`) and builds both images. Pushes to `main` and `v*` tags also push them to GHCR as one multi-arch image and sign the digest with the repo's cosign key:

```sh
cosign verify --key cosign.pub ghcr.io/cullenmcdermott/money-tracker@sha256:<digest>
```

Each architecture's image also carries a signed SBOM (CycloneDX, listing the Go modules) and SLSA provenance (the flake output and its Nix build inputs). Use that architecture's digest from `docker buildx imagetools inspect`:

```sh
cosign verify-attestation --key cosign.pub --type cyclonedx ghcr.io/cullenmcdermott/money-tracker@sha256:<arch digest>
cosign verify-attestation --key cosign.pub --type slsaprovenance1 ghcr.io/cullenmcdermott/money-tracker@sha256:<arch digest>
```

Actions are pinned to commit SHAs, so bump them by hand; the toolchain is pinned by `flake.lock` (`nix flake update`). After `go.sum` changes, update `vendorHash` in `flake.nix`: the build fails and prints the new value. Deploy by digest.

CI secrets live in Depot, not GitHub: `GHCR_TOKEN`, `COSIGN_PRIVATE_KEY` and `COSIGN_PASSWORD`. To rotate the key, run `cosign generate-key-pair`, store both values with `depot ci secrets add --repo cullenmcdermott/money-tracker`, and commit the new `cosign.pub`.
