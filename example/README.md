# MySubaru Go Client Example

This program logs in and prints the state of the first vehicle in the account. It also contains code for most other features, such as remote commands and alerts, which is commented out so that a run doesn't control the vehicle.

> **Plug-in hybrids:** the example does send one command, which starts charging. Remove the `ChargeOn` call in [example.go](example.go) if you don't want that.

## Setup

1. **Copy the sample configuration**:
   ```bash
   cp ../config.sample.yaml config.yaml
   ```

2. **Edit `config.yaml`** with your MySubaru credentials:
   ```yaml
   mysubaru:
     credentials:
       username: your-email@example.com
       password: "your-password"
       pin: "1234"
       deviceid: your-device-id
       devicename: My Go App
     region: USA
   ```

## Running the Example

### Build the example:
```bash
go build -o example-app .
```

### Run with default config:
```bash
./example-app
```

### Run with custom config:
```bash
./example-app path/to/your/config.yaml
```

### Show help:
```bash
./example-app --help
```

The device has to be registered with MySubaru first. If the example says that verification is required, register it as described under [Two-Factor Authentication](../README.md#two-factor-authentication).

## Configuration File Format

The library's `config.FromBytes` supports the following structure. The example reads only the `mysubaru` section, and always logs as text at level INFO.

```yaml
mysubaru:
  credentials:
    username: user@email.com          # MySubaru account email
    password: "Secr#TPassW0rd"       # MySubaru account password
    pin: "PIN"                       # 4-digit vehicle PIN
    deviceid: GENERATE-DEVICE-ID     # Unique device identifier
    devicename: Golang Integration   # Human-readable device name
  region: USA                        # Region: USA or CAN
timezone: "America/New_York"         # Timezone for logging
logging:
  level: INFO                        # Log level: DEBUG, INFO, WARN, ERROR
  output: JSON                       # Output format: JSON or TEXT
  source: false                      # Include source file info in logs
```

## Features Demonstrated

Runs by default:

- Authentication
- Vehicle status (odometer, engine), condition (doors, windows, tires) and trouble codes
- Climate presets (Subaru's, your own, quick start)
- EV charge settings, and starting to charge (plug-in hybrids only)

Commented out in [example.go](example.go):

- Lock, unlock and horn
- Geofence, speed fence and curfew

## Security Notes

- Never commit your `config.yaml` file to version control
- Use strong, unique passwords
- The file contains your password and PIN, so make it readable only for you (`chmod 600 config.yaml`)

## Troubleshooting

### Configuration Errors
```
Failed to load configuration: failed to read config file: open config.yaml: no such file or directory
```
**Solution**: Copy `config.sample.yaml` to `config.yaml` and update with your credentials.

### Authentication Errors
```
Authentication failed: ...
```
**Solution**: Verify your MySubaru credentials and region in `config.yaml`. Don't try again and again with a wrong password, because MySubaru locks the account.

### Network Errors
```
Failed to get vehicles: ...
```
**Solution**: Check your internet connection and MySubaru service status.

## Related

- [Main README](../README.md) - Go client library documentation
