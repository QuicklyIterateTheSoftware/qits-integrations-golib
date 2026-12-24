// Package docker drives the docker CLI the way qits-containers-javalib's
// driver does, for the Go system runner (qits-4294) and the Go bootstrap CLI
// (qits-4295): the same command lines element for element, the same belts on
// every value that reaches one, the same process discipline (a mandatory
// deadline, a bounded capture, no shell). It ports what those two use and
// nothing more; the rest of the Java library comes with its own ports.
//
// Layers, bottom up:
//
//	refuse.go, identifiers.go, belts.go  the belts; a refusal is a *RefusedError (errors.Is ErrRefused)
//	labels.go, spec.go                   LabelNamespace, ContainerSpec, VolumeSpec, VolumeView,
//	                                     LifecyclePolicy, UserNamespaces (+ the embedded seccomp profile)
//	argv.go, argv_bootstrap.go,          pure argv builders on Argv{Binary}; no I/O
//	  swarm.go, compose.go, hostrun.go
//	process.go, timeouts.go              Run, Stream, RunSeparate; the deadlines and bounds
//	gcreads.go, imagekeep.go             reads of docker's answers; the image keep rules
//	driver.go                            Driver (ContainersDriver) over a Runner seam; DockerSocketGroup
//
// A Java "null states none" parameter is "" here; where Java's null and ""
// differed (a logs or events --since) it is a *string. A Java overload pair
// is two Go names (the table below). Java's IllegalArgumentException is a
// returned *RefusedError with the same message.
//
// # Java to Go
//
//	Java                                              Go
//	DockerArgv.run (3 overloads)                      Argv.Run(ns, name, spec, labels, policy, CreateOptions)
//	DockerArgv.create (4 overloads)                   Argv.Create(ns, name, spec, labels, policy, CreateOptions)
//	DockerArgv.start / startByReference               Argv.Start / Argv.StartByReference
//	DockerArgv.stop / stopByReference                 Argv.Stop / Argv.StopByReference
//	DockerArgv.rm(bin, name) / rm(bin, List)          Argv.Rm / Argv.RmReferences
//	DockerArgv.updateRestartNo / updateMemory         Argv.UpdateRestartNo / Argv.UpdateMemory
//	DockerArgv.logsTail / logsTailSince / logsSince   Argv.LogsTail / Argv.LogsTailSince / Argv.LogsSince
//	DockerArgv.psByLabels                             Argv.PsByLabels
//	DockerArgv.psAllQuiet / psAllQuietSeparate        Argv.PsAllQuiet / Argv.PsAllQuietSeparate
//	DockerArgv.psAncestor                             Argv.PsAncestor
//	DockerArgv.ps(bin, all, noTrunc, format)          Argv.Ps
//	DockerArgv.ps(bin, all, filters, format)          Argv.PsFiltered
//	DockerArgv.psFormatFirst                          Argv.PsFormatFirst
//	DockerArgv.psImageReferences / psBuildxBuilders   Argv.PsImageReferences / Argv.PsBuildxBuilders
//	DockerArgv.events                                 Argv.Events
//	DockerArgv.pull(bin, image) / pull(bin, cfg, img) Argv.Pull / Argv.PullWithConfig
//	DockerArgv.volumeCreate(bin, ns, spec, labels)    Argv.VolumeCreate
//	DockerArgv.volumeCreate(bin, name)                Argv.VolumeCreateNamed
//	DockerArgv.volumeRm                               Argv.VolumeRm
//	DockerArgv.volumeLs(bin, Map)                     Argv.VolumeLsByLabels
//	DockerArgv.volumeLs(bin, format)                  Argv.VolumeLs
//	DockerArgv.volumeLs(bin, filters, format)         Argv.VolumeLsFiltered
//	DockerArgv.volumeInspect(bin, name)               Argv.VolumeInspect
//	DockerArgv.volumeInspect(bin, name, format)       Argv.VolumeInspectFormat
//	DockerArgv.volumeInspectDetail                    Argv.VolumeInspectDetail
//	DockerArgv.bridgeNetworkCreate                    Argv.BridgeNetworkCreate ([]KeyValue for SequencedMap)
//	DockerArgv.networkConnect / networkRm             Argv.NetworkConnect / Argv.NetworkRm
//	DockerArgv.containerInspect                       Argv.ContainerInspect
//	DockerArgv.inspectTypeContainer(bin, ref, fmt)    Argv.InspectTypeContainer
//	DockerArgv.inspectTypeContainer(bin, List)        Argv.InspectTypeContainers
//	DockerArgv.inspectTypeContainerFormat             Argv.InspectTypeContainerFormat
//	DockerArgv.inspect(bin, ref, fmt) / (bin, ref)    Argv.Inspect / Argv.InspectDocument
//	DockerArgv.imageInspect(bin, img, fmt) / (bin, i) Argv.ImageInspect / Argv.ImageInspectDocument
//	DockerArgv.imageInspectFormat                     Argv.ImageInspectFormat
//	DockerArgv.imageLs(bin) / imageLs(bin, format)    Argv.ImageLs / Argv.ImageLsFormat
//	DockerArgv.imageRm / imageRmRefs                  Argv.ImageRm / Argv.ImageRmRefs
//	DockerArgv.imagePruneDangling                     Argv.ImagePruneDangling
//	DockerArgv.systemDf(bin) / systemDf(bin, format)  Argv.SystemDf / Argv.SystemDfFormat
//	DockerArgv.systemDfVolumes                        Argv.SystemDfVolumes
//	DockerArgv.info / version                         Argv.Info / Argv.Version
//	DockerArgv.builderPrune / buildxDu                Argv.BuilderPrune / Argv.BuildxDu
//	DockerArgv.buildctlPrune / buildctlDu             Argv.BuildctlPrune / Argv.BuildctlDu
//	DockerArgv.buildxEnvironment                      BuildxEnvironment
//	DockerArgv.startAttached / rmStopped              Argv.StartAttached / Argv.RmStopped
//	DockerArgv.logsTailByReference                    Argv.LogsTailByReference
//	DockerArgv.push(bin, cfg, img) / tag / load       Argv.Push / Argv.Tag / Argv.Load
//	DockerArgv.build                                  Argv.Build
//	DockerArgv.cpIn / cpOut                           Argv.CpIn / Argv.CpOut
//	DockerArgv.networkInspect(bin, net, fmt)          Argv.NetworkInspect (-f, belted)
//	DockerArgv.networkDisconnect                      Argv.NetworkDisconnect
//	DockerArgv.images / rmiForce                      Argv.Images / Argv.RmiForce
//	DockerArgv.volumeLsDanglingShort                  Argv.VolumeLsDanglingShort
//	DockerArgv.buildxLs / buildxRm                    Argv.BuildxLs / Argv.BuildxRm
//	DockerArgv.DOCKER_SOCKET, DISK_USAGE_FORMAT,      DockerSocket, DiskUsageFormat,
//	  VOLUME_USAGE_FORMAT, IMAGE_FORMAT,                VolumeUsageFormat, ImageFormat,
//	  VOLUME_DETAIL_FORMAT, BUILDX_CONFIG_DIR           VolumeDetailFormat, BuildxConfigDir
//	SwarmArgv.labelFilter(key, value) / (key)         LabelFilter / LabelPresent
//	SwarmArgv.networkInspect                          Argv.SwarmNetworkInspect
//	SwarmArgv.serviceInspect(bin, service, format)    Argv.ServiceInspect
//	SwarmArgv.serviceLsQuiet                          Argv.ServiceLsQuiet
//	SwarmArgv.containerInspect                        Argv.SwarmContainerInspect
//	SwarmArgv.serviceForceUpdate / serviceEnvAdd      Argv.ServiceForceUpdate / Argv.ServiceEnvAdd
//	SwarmArgv.serviceLogsTail / serviceLs             Argv.ServiceLogsTail / Argv.ServiceLs
//	SwarmArgv.serviceRmReferences                     Argv.ServiceRmReferences
//	SwarmArgv.swarmInit / stackDeploy / stackRm       Argv.SwarmInit / Argv.StackDeploy / Argv.StackRm
//	SwarmArgv.secretInspect(bin, name)                Argv.SecretInspect
//	SwarmArgv.secretCreateFromStdin                   Argv.SecretCreateFromStdin
//	SwarmArgv.overlayNetworkCreate                    Argv.OverlayNetworkCreate (subnet "" for null)
//	SwarmArgv.networkLs                               Argv.NetworkLs
//	ComposeArgv.version / down                        Argv.ComposeVersion / Argv.ComposeDown
//	ExecArgv.exec                                     Argv.Exec
//	HostRunArgv.render                                Argv.HostRun
//	HostRunSpec.detached / removed / created          HostRunDetachedSpec / HostRunRemovedSpec / HostRunCreatedSpec
//	HostRunSpec.Builder.<option>                      HostRunBuilder.<Option> (same names, Go case)
//	HostArgvBelts.*                                   unexported require* in belts.go
//	ContainersIdentifiers.require*                    Require* (requireDnsServer: RequireDNSServer)
//	ContainersIdentifiers.safely                      Safely
//	LabelNamespace (ctor, key, owner, ..., owns,      NewLabelNamespace / MustLabelNamespace and methods
//	  forContainer, forOwnerVolume, forVolume,          of the same names
//	  requireOwnerLabels)
//	ContainerSpec (record + Builder)                  ContainerSpec (struct + Validate), VolumeMount, SharedMount,
//	                                                    SecurityPosture, PullPolicy
//	VolumeSpec / VolumeView / VolumeView.readOnly     VolumeSpec / VolumeView / VolumeViewReadOnly
//	LifecyclePolicy.ephemeral / idleStop /            Ephemeral / IdleStop / ExplicitLifetime
//	  explicitLifetime
//	UserNamespaces / UserNamespaces.SECCOMP_PROFILE   UserNamespaces / SeccompProfile
//	ContainerProcess.run / stream / runSeparate       Run / Stream / RunSeparate
//	ContainerProcess.Result / Separated               Result / Separated
//	ContainerProcess.STDOUT_CAP / STDERR_TAIL_CHARS   StdoutCap / StderrTailChars
//	ContainersTimeouts.<NAME>                         Timeout<Name>, <Name>MaxChars (timeouts.go)
//	ContainersDriver (the runner's subset)            ContainersDriver
//	ContainersDriver.OpResult / LogTail               OpResult / LogTail
//	ContainersDriver.UsageLine, DiskUsage,            UsageLine, DiskUsage, ImageSummary,
//	  ImageSummary, VolumeUsage, VolumeDetail           VolumeUsage, VolumeDetail
//	DockerContainersDriver (ctor)                     NewDriver(binary, ns, socketGroup, ...DriverOption)
//	DockerContainersDriver.start / stop / remove /    Driver.Start / Stop / Remove /
//	  logsTail / ensureVolume / removeVolume            LogsTail / EnsureVolume / RemoveVolume
//	DockerContainersDriver.readVolumeUsage            ReadVolumeUsage
//	DockerGcReads.diskUsage / images / volumeDetail / ReadDiskUsage / ReadImages / ReadVolumeDetail /
//	  reclaimedBytes / reclaimableBytes /               ReclaimedBytes / ReclaimableBytes /
//	  cacheSummary / linesOf                            CacheSummary / LinesOf
//	ImageKeepRules.whyKeep / removal / references /   WhyKeep / RemovalOf / ImageReferences /
//	  pinned / clean; Keep, Removal, Inputs             ImagePinned / CleanReferences; ImageKeep, ImageRemoval,
//	                                                    ImageKeepInputs
//	DockerSocketGroup (ctors, value, groupOf)         NewDockerSocketGroup / NewDockerSocketGroupAt, Value, groupOf
//
// Not ported (neither the runner nor the bootstrap calls them):
// VolumeClassifier, InteractiveArgv, the buildkitd builders (runBuildkitd,
// buildkitdStampLabel, inspectBuildkitdStamp; the bootstrap runs its
// buildkitd through HostRun), DockerArgv.wait, inspectState,
// inspectStartedAt, inspectObservation, networkInspect(bin, net),
// volumeLsByName, volumeInspectLabels, volumeLsDangling, psByVolume; the
// rest of SwarmArgv (serviceCreate, serviceUpdate, serviceScale, servicePs,
// serviceInspect(bin, ref) and its list form, serviceRm, the node, config
// and secret listings, secretInspect's list form, networkRm, psQuiet,
// goDuration); and the driver's run, inspect, listing, GC and cache methods.
package docker
