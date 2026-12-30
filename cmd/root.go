package cmd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	log2 "log"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof" //nolint:gosec // only served on localhost with --pprof; nothing else uses http.DefaultServeMux
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/sync/errgroup"

	"github.com/pterodactyl/wings/config"
	"github.com/pterodactyl/wings/environment"
	"github.com/pterodactyl/wings/internal/cron"
	"github.com/pterodactyl/wings/internal/database"
	"github.com/pterodactyl/wings/internal/network"
	"github.com/pterodactyl/wings/loggers"
	"github.com/pterodactyl/wings/loggers/cli"
	"github.com/pterodactyl/wings/remote"
	"github.com/pterodactyl/wings/router"
	"github.com/pterodactyl/wings/server"
	"github.com/pterodactyl/wings/sftp"
	"github.com/pterodactyl/wings/system"
)

var (
	configPath = config.DefaultLocation
	debug      = false
)

var rootCommand = &cobra.Command{
	Use:   "wings",
	Short: "Runs the API server allowing programmatic control of game servers for Pterodactyl Panel.",
	PreRun: func(cmd *cobra.Command, args []string) {
		initConfig()
		initLogging()
		if tls, _ := cmd.Flags().GetBool("auto-tls"); tls {
			if host, _ := cmd.Flags().GetString("tls-hostname"); host == "" {
				fmt.Println("A TLS hostname must be provided when running wings with automatic TLS, e.g.:\n\n    ./wings --auto-tls --tls-hostname my.example.com")
				os.Exit(1)
			}
		}
	},
	Run: rootCmdRun,
}

var versionCommand = &cobra.Command{
	Use:   "version",
	Short: "Prints the current executable version and exits.",
	Run: func(cmd *cobra.Command, _ []string) {
		fmt.Printf("wings v%s\nCopyright © 2018 - %d Dane Everitt & Contributors\n", system.Version, time.Now().Year())
	},
}

func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := rootCommand.ExecuteContext(ctx); err != nil {
		log2.Fatalf("failed to execute command: %s", err)
	}
}

func init() {
	rootCommand.PersistentFlags().StringVar(&configPath, "config", config.DefaultLocation, "set the location for the configuration file")
	rootCommand.PersistentFlags().BoolVar(&debug, "debug", false, "pass in order to run wings in debug mode")

	// Flags specifically used when running the API.
	rootCommand.Flags().Bool("pprof", false, "if the pprof profiler should be enabled. The profiler will bind to localhost:6060 by default")
	rootCommand.Flags().Int("pprof-block-rate", 0, "enables block profile support, may have performance impacts")
	rootCommand.Flags().Int("pprof-port", 6060, "If provided with --pprof, the port it will run on")
	rootCommand.Flags().Bool("auto-tls", false, "pass in order to have wings generate and manage its own SSL certificates using Let's Encrypt")
	rootCommand.Flags().String("tls-hostname", "", "required with --auto-tls, the FQDN for the generated SSL certificate")
	rootCommand.Flags().Bool("ignore-certificate-errors", false, "ignore certificate verification errors when executing API calls")

	rootCommand.AddCommand(versionCommand)
	rootCommand.AddCommand(configureCmd)
	rootCommand.AddCommand(newDiagnosticsCommand())
}

func fatalLog(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}

func rootCmdRun(cmd *cobra.Command, _ []string) {
	printLogo()
	slog.Debug("running in debug mode")
	slog.Info("loading configuration from file", "config_file", configPath)

	ignoreCertErrors, _ := cmd.Flags().GetBool("ignore-certificate-errors")
	if ignoreCertErrors {
		slog.Warn("running with --ignore-certificate-errors: TLS certificate host chains and name will not be verified")
	}

	if err := config.ConfigureTimezone(); err != nil {
		fatalLog("failed to detect system timezone or use supplied configuration value", "error", err)
		return
	}
	slog.Info("configured wings with system timezone", "timezone", config.Get().System.Timezone)
	if err := config.ConfigureDirectories(); err != nil {
		fatalLog("failed to configure system directories for pterodactyl", "error", err)
		return
	}
	if err := config.EnsurePterodactylUser(); err != nil {
		fatalLog("failed to create pterodactyl system user", "error", err)
		return
	}
	if err := config.ConfigurePasswd(); err != nil {
		fatalLog("failed to configure container passwd file", "error", err)
		return
	}
	slog.Info("configured system user successfully",
		"username", config.Get().System.Username,
		"uid", config.Get().System.User.Uid,
		"gid", config.Get().System.User.Gid,
	)
	if err := config.EnableLogRotation(); err != nil {
		fatalLog("failed to configure log rotation on the system", "error", err)
		return
	}

	t := config.Get().Token
	panelHTTPClient := &http.Client{
		Timeout: time.Second * time.Duration(config.Get().RemoteQuery.Timeout),
	}
	if ignoreCertErrors {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // opt-in via --ignore-certificate-errors
		}
		panelHTTPClient.Transport = transport
	}
	pclient := remote.New(
		config.Get().PanelLocation,
		remote.WithCredentials(t.ID, t.Token),
		remote.WithHttpClient(panelHTTPClient),
	)

	if err := database.Initialize(); err != nil {
		fatalLog("failed to initialize database", "error", err)
		return
	}

	manager, err := server.NewManager(cmd.Context(), pclient)
	if err != nil {
		fatalLog("failed to load server configurations", "error", err)
		return
	}

	if err := environment.ConfigureDocker(cmd.Context()); err != nil {
		fatalLog("failed to configure docker environment", "error", err)
		return
	}

	if err := config.WriteToDisk(config.Get()); err != nil {
		if !errors.Is(err, syscall.EROFS) {
			slog.Error("failed to write configuration to disk", "error", err)
		} else {
			slog.Debug("failed to write configuration to disk", "error", err)
		}
	}

	// Just for some nice log output.
	for _, s := range manager.All() {
		slog.Info("finished loading configuration for server", "server", s.ID())
	}

	states, err := manager.ReadStates()
	if err != nil {
		slog.Error("failed to retrieve locally cached server states from disk, assuming all servers in offline state", "error", err)
	}

	ticker := time.NewTicker(time.Minute)
	// Every minute, write the current server states to the disk to allow for a more
	// seamless hard-reboot process in which wings will re-sync server states based
	// on its last tracked state.
	go func() {
		for {
			select {
			case <-ticker.C:
				if err := manager.PersistStates(); err != nil {
					slog.Warn("failed to persist server states to disk", "error", err)
				}
			case <-cmd.Context().Done():
				ticker.Stop()
				return
			}
		}
	}()

	// Limit to 4 servers being bootstrapped concurrently on Wings.
	var g errgroup.Group
	g.SetLimit(4)
	for _, serv := range manager.All() {
		s := serv

		// For each server ensure the minimal environment is configured for the server.
		if err := s.CreateEnvironment(); err != nil {
			s.Log().Error("could create base environment for server...")
			continue
		}

		g.Go(func() error {
			s.Log().Info("configuring server environment and restoring to previous state")
			var st string
			if state, exists := states[s.ID()]; exists {
				st = state
			}

			// Use a timed context here to avoid booting issues where Docker hangs for a
			// specific container that would cause Wings to be un-bootable until the entire
			// machine is rebooted. It is much better for us to just have a single failed
			// server instance than an entire offline node.
			//
			// @see https://github.com/pterodactyl/panel/issues/2475
			// @see https://github.com/pterodactyl/panel/issues/3358
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Second*30)
			defer cancel()

			r, err := s.Environment.IsRunning(ctx)
			// We ignore missing containers because we don't want to actually block booting of wings at this
			// point. If we didn't do this, and you pruned all the images and then started wings you could
			// end up waiting a long period of time for all the images to be re-pulled on Wings boot rather
			// than when the server itself is started.
			if err != nil && !cerrdefs.IsNotFound(err) {
				s.Log().Error("error checking server environment status", "error", err)
			}

			// Check if the server was previously running. If so, attempt to start the server now so that Wings
			// can pick up where it left off. If the environment does not exist at all, just create it and then allow
			// the normal flow to execute.
			//
			// This does mean that booting wings after a catastrophic machine crash and wiping out the Docker images
			// as a result will result in a slow boot.
			if !r && (st == environment.ProcessRunningState || st == environment.ProcessStartingState) {
				if err := s.HandlePowerAction(server.PowerActionStart); err != nil {
					s.Log().Warn("failed to return server to running state", "error", err)
				}
			} else if r || (!r && s.IsRunning()) {
				// If the server is currently running on Docker, mark the process as being in that state.
				// We never want to stop an instance that is currently running external from Wings since
				// that is a good way of keeping things running even if Wings gets in a very corrupted state.
				//
				// This will also validate that a server process is running if the last tracked state we have
				// is that it was running, but we see that the container process is not currently running.
				s.Log().Info("detected server is running, re-attaching to process...")

				s.Environment.SetState(environment.ProcessRunningState)
				if err := s.Environment.Attach(ctx); err != nil {
					s.Log().Warn("failed to attach to running server environment", "error", err)
				}
			} else {
				// At this point we've determined that the server should indeed be in an offline state, so we'll
				// make a call to set that state just to ensure we don't ever accidentally end up with some invalid
				// state being tracked.
				s.Environment.SetState(environment.ProcessOfflineState)
			}

			if state := s.Environment.State(); state == environment.ProcessStartingState || state == environment.ProcessRunningState {
				s.Log().Debug("re-syncing server configuration for already running server")
				if err := s.Sync(); err != nil {
					s.Log().Error("failed to re-sync server configuration", "error", err)
				}
			}
			return nil
		})
	}

	// Wait until all the servers are ready to go before we fire up the SFTP and HTTP servers.
	_ = g.Wait()
	defer func() {
		// Cancel the context on all the running servers at this point, even though the
		// program is just shutting down.
		for _, s := range manager.All() {
			s.CtxCancel()
		}
	}()

	if scheduler, err := cron.Scheduler(cmd.Context(), manager); err != nil {
		fatalLog("failed to initialize cron system", "error", err)
	} else {
		slog.Info("starting cron processes", "subsystem", "cron")
		scheduler.StartAsync()
		defer scheduler.Stop()
	}

	httpConnections, sftpConnections := connectionLimits()
	slog.Info("limiting the number of open connections, raise the open file limit for Wings to allow more", "http", httpConnections, "sftp", sftpConnections)

	go func() {
		// Run the SFTP server.
		srv := sftp.New(manager)
		srv.MaxConnections = sftpConnections
		if err := srv.Run(); err != nil {
			fatalLog("failed to initialize the sftp server", "error", err)
			return
		}
	}()

	go func() {
		slog.Info("updating server states on Panel: marking installing/restoring servers as normal")
		// Update all the servers on the Panel to be in a valid state if they're
		// currently marked as installing/restoring now that Wings is restarted.
		if err := pclient.ResetServersState(cmd.Context()); err != nil {
			slog.Error("failed to reset server states on Panel: some instances may be stuck in an installing/restoring state unexpectedly", "error", err)
		}
	}()

	sys := config.Get().System
	// Ensure the archive directory exists.
	if err := os.MkdirAll(sys.ArchiveDirectory, 0o700); err != nil {
		slog.Error("failed to create archive directory", "error", err)
	}

	// Ensure the backup directory exists.
	if err := os.MkdirAll(sys.BackupDirectory, 0o700); err != nil {
		slog.Error("failed to create backup directory", "error", err)
	}

	autotls, _ := cmd.Flags().GetBool("auto-tls")
	tlshostname, _ := cmd.Flags().GetString("tls-hostname")
	if autotls && tlshostname == "" {
		autotls = false
	}

	api := config.Get().Api
	slog.Info("configuring internal webserver",
		"use_ssl", api.Ssl.Enabled,
		"use_auto_tls", autotls,
		"host_address", api.Host,
		"host_port", api.Port,
	)

	// Create a new HTTP server instance to handle inbound requests from the Panel
	// and external clients.
	s := router.NewServer(api.Host+":"+strconv.Itoa(api.Port), router.Configure(manager, pclient), config.DefaultTLSConfig.Clone())
	listener, err := net.Listen("tcp", s.Addr)
	if err != nil {
		fatalLog("failed to configure HTTP server", "error", err)
	}
	listener = network.LimitListener(listener, httpConnections, "http")

	// Save the state of every server and stop serving requests when Wings is asked
	// to stop. The servers themselves keep running, and are picked up again when
	// Wings next starts.
	go func() {
		<-cmd.Context().Done()
		slog.Info("received shutdown signal, shutting down")
		shutdownServer(manager, s)
	}()

	profile, _ := cmd.Flags().GetBool("pprof")
	if profile {
		if r, _ := cmd.Flags().GetInt("pprof-block-rate"); r > 0 {
			runtime.SetBlockProfileRate(r)
		}
		// Catch at least 1% of mutex contention issues.
		runtime.SetMutexProfileFraction(100)

		profilePort, _ := cmd.Flags().GetInt("pprof-port")
		go func() {
			srv := &http.Server{
				Addr:              fmt.Sprintf("localhost:%d", profilePort),
				ReadHeaderTimeout: time.Second * 10,
			}
			_ = srv.ListenAndServe()
		}()
	}

	// Check if the server should run with TLS but using autocert.
	if autotls {
		m := autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			Cache:      autocert.DirCache(path.Join(sys.RootDirectory, "/.tls-cache")),
			HostPolicy: autocert.HostWhitelist(tlshostname),
		}

		slog.Info("webserver is now listening with auto-TLS enabled; certificates will be automatically generated by Let's Encrypt", "hostname", tlshostname)

		// Hook autocert into the main http server.
		s.TLSConfig.GetCertificate = m.GetCertificate
		s.TLSConfig.NextProtos = append(s.TLSConfig.NextProtos, acme.ALPNProto) // enable tls-alpn ACME challenges

		// Start the autocert server.
		go func() {
			if err := router.NewServer(":http", m.HTTPHandler(nil), nil).ListenAndServe(); err != nil {
				slog.Error("failed to serve autocert http server", "error", err)
			}
		}()
		// Start the main http server with TLS using autocert.
		if err := s.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatalLog("failed to configure HTTP server using auto-tls", "auto_tls", true, "tls_hostname", tlshostname, "error", err)
		}
		return
	}

	// Check if main http server should run with TLS. Otherwise, reset the TLS
	// config on the server and then serve it over normal HTTP.
	if api.Ssl.Enabled {
		if err := s.ServeTLS(listener, api.Ssl.CertificateFile, api.Ssl.KeyFile); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatalLog("failed to configure HTTPS server", "auto_tls", false, "error", err)
		}
		return
	}
	s.TLSConfig = nil
	if err := s.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fatalLog("failed to configure HTTP server", "error", err)
	}
}

// shutdownServer saves the state of every server and stops the HTTP server,
// which returns from Serve so that Wings can exit.
func shutdownServer(manager *server.Manager, srv *http.Server) {
	if err := manager.PersistStates(); err != nil {
		slog.Warn("failed to persist server states to disk", "error", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		slog.Warn("failed to stop the HTTP server cleanly", "error", err)
		_ = srv.Close()
	}
}

// connectionLimits returns the number of connections the HTTP and SFTP servers
// may each have open at once. Every connection uses a file descriptor, so the
// limits are based on the open file limit for the process, leaving room for
// everything else Wings does. Raise the open file limit to allow more.
func connectionLimits() (int, int) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 3072, 1024
	}
	limit := rl.Cur
	if limit > 1<<20 {
		limit = 1 << 20
	}
	available := int(limit) - 1024
	if available < int(limit)/2 {
		available = int(limit) / 2
	}
	return available * 3 / 4, available / 4
}

// Reads the configuration from the disk and then sets up the global singleton
// with all the configuration values.
func initConfig() {
	if !filepath.IsAbs(configPath) {
		d, err := filepath.Abs(configPath)
		if err != nil {
			log2.Fatalf("cmd/root: failed to get path to config file: %s", err)
		}
		configPath = d
	}

	err := config.FromFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			exitWithConfigurationNotice()
		}
		log2.Fatalf("cmd/root: error while reading configuration file: %s", err)
	}
	if debug && !config.Get().Debug {
		config.SetDebugViaFlag(debug)
	}
}

// Configures the global logger so that we can call it from any location
// in the code without having to pass around a logger instance.
func initLogging() {
	dir := config.Get().System.LogDirectory
	if err := os.MkdirAll(path.Join(dir, "/install"), 0o700); err != nil {
		log2.Fatalf("cmd/root: failed to create install directory path: %s", err)
	}
	p := filepath.Join(dir, "/wings.log")
	w, err := loggers.NewRotator(p)
	if err != nil {
		log2.Fatalf("cmd/root: failed to create wings log: %s", err)
	}
	level := slog.LevelInfo
	if config.Get().Debug {
		level = slog.LevelDebug
	}
	handler := slog.NewMultiHandler(cli.New(os.Stderr, level, true), cli.New(w, level, false))
	slog.SetDefault(slog.New(handler))
	slog.Info("writing log files to disk", "path", p)
}

// Prints the wings logo, nothing special here!
func printLogo() {
	fmt.Printf(`
                     ____
__ `+"\x1b[34m\x1b[1m"+`Pterodactyl`+"\x1b[0m"+` _____/___/_______ _______ ______
\_____\    \/\/    /   /       /  __   /   ___/
   \___\          /   /   /   /  /_/  /___   /
        \___/\___/___/___/___/___    /______/
                            /_______/ `+"\x1b[1m"+`%s`+"\x1b[0m"+`

Copyright © 2018 - %d Dane Everitt & Contributors

Website:  https://pterodactyl.io
 Source:  https://github.com/pterodactyl/wings
License:  https://github.com/pterodactyl/wings/blob/develop/LICENSE

This software is made available under the terms of the MIT license.
The above copyright notice and this permission notice shall be included
in all copies or substantial portions of the Software.%s`, system.Version, time.Now().Year(), "\n\n")
}

func exitWithConfigurationNotice() {
	fmt.Printf(`
`+"\x1b[41m\x1b[37m\x1b[1m"+`Error: Configuration File Not Found`+"\x1b[0m"+`

Wings was not able to locate your configuration file, and therefore is not
able to complete its boot process. Please ensure you have copied your instance
configuration file into the default location below.

Default Location: %s

`+"\x1b[33m"+`This is not a bug with this software. Please do not make a bug report
for this issue, it will be closed.`+"\x1b[0m"+`

`, config.DefaultLocation)
	os.Exit(1)
}
