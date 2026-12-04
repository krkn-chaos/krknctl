![build](https://github.com/krkn-chaos/krknctl/actions/workflows/build.yaml/badge.svg)
![test](https://github.com/krkn-chaos/krknctl/actions/workflows/test.yaml/badge.svg)
![coverage](https://krkn-chaos.github.io/krkn-lib-docs/coverage_badge_krknctl.svg)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/10651/badge)](https://www.bestpractices.dev/projects/10651)

![krknctl_logo.jpg](media/krknctl_logo.png)

# krknctl
## [krkn](https://github.com/krkn-chaos/krkn) chaos CLI

<br/>
<br/>

> [!CAUTION]  
> __The tool is currently in beta stage, use it at your own risk.__

<br/>

> [!WARNING]
> **krkn-dashboard is deprecated.** If you are looking for a UI to interact with krkn, please use [krkn-operator](https://github.com/krkn-chaos/krkn-operator) instead.

<br/>

## Overview:
`Krknctl` is a tool designed to run and orchestrate [krkn](https://github.com/krkn-chaos/krkn) chaos scenarios utilizing 
container images from the [krkn-hub](https://github.com/krkn-chaos/krkn-hub). 
Its primary objective is to streamline the usage of `krkn` by providing features like:

- Command auto-completion
- Input validation
- Scenario descriptions and detailed instructions

and much more, effectively abstracting the complexities of the container environment. 
This allows users to focus solely on implementing chaos engineering practices without worrying about runtime complexities.

### Listing available scenarios

`krknctl list available` displays the image size and signature status for each
scenario. The `Signature` column reports one of:

- `signed`: a trusted signature was verified;
- `unsigned`: no signature was found;
- `untrusted`: signatures were found but none matched a trusted key;
- `unknown`: verification could not be completed.

<br/>

### Configuring custom image registries

Image and Quay API URIs are built from URL path components. Values used as a
single component, such as an organisation or image name, must be non-empty and
must not be `.` or `..` or contain `/`. Invalid values now return an error
instead of being used to build a URI.

Settings that intentionally represent a path are split at `/`. For example,
the custom-registry Assist repository can be `team/assist`, and the default
Quay API path is `api/v1/repository`. Other image and repository name settings
are single components and cannot contain `/`. Each component in a path must
still be non-empty and cannot be `.` or `..`. Components are escaped separately
when the URI is built, so spaces and other reserved URL characters are
percent-encoded.

These rules also apply to the repository path appended to a custom registry
URL. Do not put a slash inside a single organisation or image-name value; use a
path-valued setting where nested repository paths are supported.

<br/>


## Documentation:

Instructions on how to setup, configure and run Kraken can be found in the [documentation](https://krkn-chaos.dev/docs/krknctl/).
