# Conduktor CLI Documentation

The Conduktor CLI is a command-line tool for interacting with Conduktor Console and Gateway services. 

It provides a kubectl-like experience for managing [Conduktor resources](https://docs.conduktor.io/guide/reference).

## Configuration
Before using the CLI, ensure you have set the necessary environment variables for connecting to Conduktor Console and/or Gateway. 

See [Environment Variable Configuration](./env-var-config.md) for details.

## Global Flags

All commands support these global flags:

- `-v, --verbose`: Verbose output (can be repeated: `-v` for debug, `-vv` for trace)
- `--permissive`: Permissive mode, allow undefined environment variables

## Commands Overview

### Core Resource Management Commands

#### `apply`
Upsert (create or update) resources on Conduktor from YAML/JSON files.

**Usage:**
```bash
conduktor apply -f <file>
conduktor apply -f <folder> --recursive
```

**Flags:**
- `-f, --file`: File or folder path (required, can be repeated)
- `-r, --recursive`: Apply all .yaml/.yml files in folder and subfolders
- `--dry-run`: Test changes without applying them
- `--print-diff`: Show differences between current and new resource
- `--parallelism`: Number of parallel operations (1-100, default: 1)
- `--enable-state`: Enable state management (see [State Management](./state_management.md))
- `--state-file`: Custom state file path (see [State Management](./state_management.md))

**Examples:**
```bash
# Apply single file
conduktor apply -f resource.yaml

# Apply multiple files
conduktor apply -f file1.yaml -f file2.yaml

# Apply all YAML files recursively
conduktor apply -f ./configs --recursive

# Dry run with diff
conduktor apply -f resource.yaml --dry-run --print-diff
```

#### `get`
Retrieve resources from Conduktor.

**Usage:**
```bash
conduktor get <resource-kind> [name]
conduktor get all
```

**Flags:**
- `-o, --output`: Output format (yaml|json|name, default: yaml)

**Examples:**
```bash
# List all resources
conduktor get all

# Get specific resource type
conduktor get topics

# Get specific resource by name
conduktor get User alice@mycompany.io

# Output as JSON
conduktor get Groups -o json

# Filter by backend (only useful for dual setup)
conduktor get all --gateway
conduktor get all --console
```

#### `delete`
Delete resources from Conduktor.

**Usage:**
```bash
conduktor delete -f <file>
conduktor delete <resource-kind> <name>
```

**Flags:**
- `-f, --file`: File or folder path
- `-r, --recursive`: Delete from all files in folder and subfolders
- `--dry-run`: Test deletion without executing
- `--enable-state`: Enable state management (see [State Management](./state_management.md))
- `--state-file`: Custom state file path (see [State Management](./state_management.md))

**Examples:**
```bash
# Delete from file
conduktor delete -f resource.yaml

# Delete specific resource
conduktor delete topic my-topic

# Dry run deletion
conduktor delete -f resource.yaml --dry-run
```

#### `edit`
Edit a resource in a text editor and apply changes.

**Usage:**
```bash
conduktor edit <resource-kind> <name>
```

**Examples:**
```bash
# Edit a topic
conduktor edit topic my-topic

# Edit a consumer group
conduktor edit consumergroup my-group
```

### Template and Development Commands

#### `template`
Generate YAML templates for resources.

Without a name, returns a built-in example for the kind. With a name, fetches a server-side resource template curated in Console — currently supported for `Topic` and `Connector` only. `--list` and `--interactive` discover available server-side templates.

**Usage:**
```bash
conduktor template <resource-kind> [template-name]
```

**Flags:**
- `-o, --output`: Write template to file
- `-e, --edit`: Edit template after creation (requires --output)
- `-a, --apply`: Apply template after editing (requires --edit)
- `-l, --list`: Print available server-side template names (one per line) and exit. Mutually exclusive with a template name and `--interactive`.
- `-i, --interactive`: List server-side templates and prompt to pick one. Mutually exclusive with a template name and `--list`.

**Examples:**
```bash
# Print template to stdout
conduktor template topic

# Save template to file
conduktor template topic -o topic-template.yaml

# Create, edit, and apply template
conduktor template topic -o topic.yaml -e -a

# Fetch a server-side template by name (Topic or Connector only)
conduktor template Topic high-partition-topic

# List available server-side templates
conduktor template Topic --list

# Pick a server-side template interactively
conduktor template Topic --interactive
```

### Utility Commands

#### `login`
Authenticate to Console backend using username/password provided as env var and obtain JWT token used for following queries.

**Usage:**
```bash
conduktor login
```

**Requirements:**
- CDK_USER and CDK_PASSWORD environment variables must be set

#### `version`
Display CLI version information.

**Usage:**
```bash
conduktor version
```

#### `sql`
Execute SQL queries on indexed topics (when available).

**Usage:**
```bash
conduktor sql "SELECT * FROM my_topic LIMIT 10"
```

**Flags:**
- `-n, --num-line`: Number of lines to display (default: 100)

#### `consume`
Read the records of a topic and print each value on its own line (beta, needs Console 1.50.0 or later).

**Usage:**
```bash
conduktor consume orders --cluster prod --all
conduktor consume orders --cluster prod --all -p 0 -p 2 -K ' => '
conduktor consume orders --cluster prod --last 5
conduktor consume orders --cluster prod --from 1h -c 100
conduktor consume orders --cluster prod --offset 0:1200,2:37
conduktor consume orders --cluster prod --from 2026-01-01T00:00:00Z -J | jq .value.data
```

**Flags:**
- `--cluster`: Name of the cluster (required)
- `-p, --partition`: Partition to read, repeatable (all partitions by default)
- `--from`: Where to start: `beginning`, an ISO-8601 instant or a duration ago such as `1h` or `2d`
- `--offset`: Where to start in a partition, as `partition:offset`, repeatable or comma-separated; only those partitions are read
- `--until`: Where to stop: `end`, an ISO-8601 instant or a duration ago such as `10m`
- `-c, --count`: Stop after this many records
- `--last`: Read the N newest records of the topic
- `--all`: Read the whole topic, from the beginning to the end
- `--per-partition`: With `--last`, read the N newest records of each partition
- `-J, --json`: Print each record as JSON, one per line
- `-K, --key-delimiter`: Print the key, this delimiter, then the value
- `--max-payload-size`: Largest key or value to read whole, such as `512KB` or `2MB`, up to `16MB` (Console's record size limit by default)
- `-q, --quiet`: Do not print the `%` status lines

A read needs `--last`, `-c`, `--from`, `--offset` or `--until`, or `--all` to read the whole topic.
Console returns at most 10,000 records per request: `consume` goes on from where each request stopped, so a whole topic can be read.
Without `--until`, it stops at the end of the topic, or at the records written after it started. `--last` reads at most 10,000 records;
when it stops at that limit, a `%` line says so even with `-q`. The last status line gives the next offsets, to pass to `--offset`.
Console does not return a key or value over its record size limit (`CDK_KAFKAADMIN_RECORDSIZELIMIT`, 100 KiB by default): it is printed empty with a `%` line,
a last `%` line counts these records even with `-q`, and `produce -J` refuses them rather than write them empty. `--max-payload-size` raises the limit for
the read, up to 16 MB; a Console without this option ignores it.
Status lines start with `%` and go to stderr. The exit code is 1 when the read fails, including when the stream stops before its end.

#### `produce`
Write each line of stdin, or of a file, as a record (beta, needs Console 1.50.0 or later).

**Usage:**
```bash
echo hello | conduktor produce events --cluster dev -k k1 -H source=cli
conduktor produce users --cluster dev -K , -l users.csv
conduktor consume orders --cluster prod -J | conduktor produce orders-copy --cluster prod -J
conduktor produce users --cluster prod -k user-42 --tombstone
```

**Flags:**
- `--cluster`: Name of the cluster (required)
- `-k, --key`: Key of every record
- `-K, --key-delimiter`: Split each line at the first delimiter into key and value
- `-H, --header`: Header `name=value`, repeatable
- `-p, --partition`: Partition to write to (`-1`, the default, lets the key choose)
- `-l, --file`: Read the records from this file instead of stdin
- `-J, --json`: Read one record per line as `consume -J` prints it, and print `-T` results as JSON
- `--dry-run`: Check every record against Console without writing it
- `-T, --report`: Print where each record was written
- `--tombstone`: Write one record with the `-k` key and a null value
- `-q, --quiet`: Do not print the `%` status lines

A line holding a JSON object or array is written as JSON, anything else as a string; without a type, Console uses the latest schema of the topic's subject when there is one.
Records go in batches of 500 (and at most 5 MB). Console checks a whole batch before writing it, so a refused batch writes nothing, while the batches before it are written; the error names the batch and its input lines, and the input line of the record Console refused.
A batch that fails while Kafka writes it, with an error 500 such as a record over the producer's `max.request.size`, may be partly written: check the topic before writing it again.
Status lines start with `%` and go to stderr. The exit code is 1 when a write fails.

#### `run`
Execute predefined actions/operations.

**Usage:**
```bash
conduktor run <action-name>
```

**Note:** Available actions depend on your Conduktor configuration and enabled features.

#### `token`
Manage admin and application instance tokens.

**Usage:**
```bash
conduktor token list admin
conduktor token list application-instance
```

## Resource Types

The CLI supports various resource types. See [Conduktor resource reference](https://docs.conduktor.io/guide/reference) documentation for more details.

## Working with Files

### File Format
Resources are defined in YAML or JSON format following this structure:

```yaml
apiVersion: v1
kind: Topic
metadata:
  name: my-topic
spec:
  # resource-specific configuration
```

### Batch Operations
You can work with multiple resources in several ways:

1. **Multiple files**: `conduktor apply -f file1.yaml -f file2.yaml`
2. **Folder**: `conduktor apply -f ./configs`
3. **Recursive folder**: `conduktor apply -f ./configs --recursive`
4. **Multiple resources in one file**: Separate resources with `---`

### Error Handling
- The CLI will report errors for individual resources while continuing to process others
- Use `--dry-run` to validate configurations before applying
- Check exit codes: 0 for success, non-zero for errors



