<!--BEGIN_BANNER_IMAGE-->

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="/.github/banner_dark.png">
  <source media="(prefers-color-scheme: light)" srcset="/.github/banner_light.png">
  <img style="width:100%;" alt="El icono de LiveKit, el nombre del repositorio y código de ejemplo en el fondo." src="https://raw.githubusercontent.com/livekit/livekit/main/.github/banner_light.png">
</picture>

<!--END_BANNER_IMAGE-->

<div align="center">

[🇺🇸 English](README.md) · [🇪🇸 Español](README.es.md)

</div>

# LiveKit: Infraestructura en tiempo real para voz, video y agentes de IA

[LiveKit](https://livekit.com) es una plataforma de código abierto para crear agentes de voz, video y inteligencia física.
Este repositorio contiene el servidor LiveKit: una SFU WebRTC escalable y distribuida que transmite audio, video y
datos en tiempo real entre personas, dispositivos y modelos de IA. Los SDK, los frameworks de agentes y los servicios
complementarios aparecen en la tabla del final de esta página.

El servidor LiveKit está escrito en Go y utiliza la excelente implementación [Pion WebRTC](https://github.com/pion/webrtc).

[![Estrellas de GitHub](https://img.shields.io/github/stars/livekit/livekit?style=social&label=Star&maxAge=2592000)](https://github.com/livekit/livekit/stargazers/)
[![Comunidad de Slack](https://img.shields.io/endpoint?url=https%3A%2F%2Flivekit.io%2Fbadges%2Fslack)](https://livekit.io/join-slack)
[![Twitter Follow](https://img.shields.io/twitter/follow/livekit)](https://twitter.com/livekit)
[![Consultar DeepWiki](https://img.shields.io/badge/Consultar-DeepWiki-blue)](https://deepwiki.com/livekit/livekit)
[![Última versión de GitHub](https://img.shields.io/github/v/release/livekit/livekit)](https://github.com/livekit/livekit/releases/latest)
[![Estado del workflow de GitHub](https://img.shields.io/github/actions/workflow/status/livekit/livekit/buildtest.yaml?branch=master)](https://github.com/livekit/livekit/actions/workflows/buildtest.yaml)
[![Licencia](https://img.shields.io/github/license/livekit/livekit)](https://github.com/livekit/livekit/blob/master/LICENSE)

### 🧰 Stack tecnológico

[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![WebRTC](https://img.shields.io/badge/WebRTC-Pion-27A2E2?logo=webrtc&logoColor=white)](https://github.com/pion/webrtc)
[![Docker](https://img.shields.io/badge/Docker-2496ED?logo=docker&logoColor=white)](https://www.docker.com)
[![Kubernetes](https://img.shields.io/badge/Kubernetes-326CE5?logo=kubernetes&logoColor=white)](https://kubernetes.io)
[![Redis](https://img.shields.io/badge/Redis-DC382D?logo=redis&logoColor=white)](https://redis.io)
[![JWT](https://img.shields.io/badge/JWT-Authentication-000000?logo=jsonwebtokens&logoColor=white)](https://jwt.io)

<!--BEGIN_AGENTS_INFO-->
> [!IMPORTANT]
> Si estás creando Voice AI, [LiveKit Agents](https://github.com/livekit/agents) es el SDK para agentes de voz en tiempo real orientados a código. STT, LLM, TTS, detección de turnos, [voz expresiva](https://docs.livekit.io/agents/models/tts/expressive/), [precisión de palabras clave](https://docs.livekit.io/agents/models/stt/keyterms/), uso de herramientas y telefonía vienen incluidos en el framework. Está disponible para [Python](https://github.com/livekit/agents) y [Node.js](https://github.com/livekit/agents-js).
>
> LiveKit Agents encaja especialmente bien en atención al cliente, salud, servicios financieros y llamadas salientes. Prueba las [demostraciones en vivo](https://livekit.com/agents).
>
> ```python
> # agent.py
> from livekit import agents
> from livekit.agents import Agent, AgentServer, AgentSession, STTContextOptions, TurnHandlingOptions, inference
>
> server = AgentServer()
>
>
> @server.rtc_session(agent_name="my-agent")
> async def my_agent(ctx: agents.JobContext):
>     session = AgentSession(
>         stt=inference.STT(model="deepgram/nova-3", language="multi"),
>         llm=inference.LLM(model="google/gemma-4-31b-it"),
>         tts=inference.TTS(model="inworld/inworld-tts-2", voice="Ashley"),
>         turn_handling=TurnHandlingOptions(turn_detection=inference.TurnDetector()),
>         stt_context_options=STTContextOptions(keyterms=["LiveKit", "Acme Corp"]),
>         expressive=True,
>     )
>     await session.start(room=ctx.room, agent=Agent(instructions="You are a helpful voice AI assistant."))
>     await session.generate_reply(instructions="Greet the user and offer your assistance.")
>
>
> if __name__ == "__main__":
>     agents.cli.run_app(server)
> ```
>
> Los modelos proceden de [LiveKit Inference](https://docs.livekit.io/agents/models/) sin claves de API específicas por proveedor, y LiveKit Cloud gestiona el [despliegue](https://docs.livekit.io/deploy/agents/) y la [observabilidad](https://docs.livekit.io/deploy/observability/). Consulta la documentación en [docs.livekit.io/agents](https://docs.livekit.io/agents/).
>
> ¿Usas un agente de programación? Instala la habilidad de LiveKit con `npx skills add livekit/agent-skills` y añade el MCP de documentación en `https://docs.livekit.io/mcp/` (consulta la [guía de compatibilidad con agentes de programación](https://docs.livekit.io/intro/coding-agents/)).
<!--END_AGENTS_INFO-->

## Utilizado en producción por

LiveKit procesa miles de millones de llamadas al año para empresas como Salesforce, Nvidia, Oracle, SAP,
Deutsche Telekom, Spotify, Tinder, Coursera, Headspace, Skydio, Retell, Decagon, Cresta y HeyGen. Consulta cómo
[Assort Health](https://livekit.com/customers/assort-health), [Playback](https://livekit.com/customers/playback) y
[Polymath Robotics](https://livekit.com/customers/polymath) lo utilizan, o descubre [más clientes](https://livekit.com/customers).

## Características

-   SFU WebRTC (Unidad de Reenvío Selectivo) escalable y distribuida
-   Personas, dispositivos y agentes de IA se unen a la misma sala como participantes, con
    [despacho de agentes](https://docs.livekit.io/agents/server/agent-dispatch/) para enrutar agentes automáticamente o bajo demanda
-   SDK modernos y completos para web, móvil, escritorio, sistemas embebidos y servidor
-   Diseñado para producción, con compatibilidad con autenticación JWT
-   Redes y conectividad robustas mediante UDP/TCP/TURN
-   Fácil de desplegar: binario único, Docker o Kubernetes
-   Funciones avanzadas, entre ellas:
    -   [detección de hablantes](https://docs.livekit.io/transport/media/subscribe/)
    -   [simulcast](https://docs.livekit.io/transport/media/publish/)
    -   [suscripción selectiva](https://docs.livekit.io/transport/media/subscribe/)
    -   [API de moderación](https://docs.livekit.io/intro/basics/rooms-participants-tracks/participants/)
    -   [cifrado de extremo a extremo](https://docs.livekit.io/transport/media/encryption/)
    -   Códecs SVC (VP9, AV1)
    -   [pistas de datos](https://docs.livekit.io/transport/data/data-tracks/) para telemetría de baja latencia y teleoperación
    -   [telefonía](https://docs.livekit.io/telephony/) mediante SIP
    -   [webhooks](https://docs.livekit.io/intro/basics/rooms-participants-tracks/webhooks-events/)
    -   [arquitectura distribuida y multirregional](https://docs.livekit.io/transport/self-hosting/distributed/)

## Documentación y guías

https://docs.livekit.io

¿Trabajas con un agente de programación? Facilítale el [servidor MCP de documentación de LiveKit](https://docs.livekit.io/mcp/) o comienza con la [guía para agentes de programación](https://docs.livekit.io/intro/coding-agents/).

## Demostraciones en vivo

-   [Habla con un agente de voz](https://livekit.com) creado con LiveKit Agents
-   [LiveKit Meet](https://meet.livekit.io) ([código fuente](https://github.com/livekit-examples/meet))
-   [Audio espacial](https://spatial-audio-demo.livekit.io/) ([código fuente](https://github.com/livekit-examples/spatial-audio))
-   Transmisión en vivo desde OBS Studio ([código fuente](https://github.com/livekit-examples/livestream))

## Instalación

> [!TIP]
> Recomendamos instalar [LiveKit CLI](https://github.com/livekit/livekit-cli) junto con el servidor. Permite acceder a
> las API del servidor, crear tokens, generar tráfico de prueba y preparar y desplegar agentes.

Lo siguiente instalará el servidor multimedia de LiveKit:

### macOS

```shell
brew install livekit
```

### Linux

```shell
curl -sSL https://get.livekit.io | bash
```

### Windows

Descarga la [última versión aquí](https://github.com/livekit/livekit/releases/latest)

## Primeros pasos

### Iniciar LiveKit

Inicia LiveKit en modo desarrollo ejecutando `livekit-server --dev`. Utilizará un par de API key/secret de ejemplo.

```
API Key: devkey
API Secret: secret
```

Para personalizar la configuración de producción, consulta nuestra [documentación de despliegue](https://docs.livekit.io/transport/self-hosting/deployment/)

### Crear un token de acceso

Un usuario que se conecta a una sala de LiveKit necesita un [token de acceso](https://docs.livekit.io/frontends/build/authentication/). Los
tokens de acceso (JWT) codifican la identidad del usuario y los permisos de la sala que se le han concedido. Puedes generar un token con nuestra
CLI:

```shell
lk token create \
    --api-key devkey --api-secret secret \
    --join --room my-first-room --identity user1 \
    --valid-for 24h
```

### Probar con una aplicación de ejemplo

Abre nuestra [aplicación de ejemplo](https://example.livekit.io) e introduce un token generado para conectarte a tu servidor LiveKit.

Una vez conectado, tu video y audio se publicarían en tu nueva instancia de LiveKit.

### Simular un editor de prueba

```shell
lk room join \
    --url ws://localhost:7880 \
    --api-key devkey --api-secret secret \
    --identity bot-user1 \
    --publish-demo \
    my-first-room
```

Este comando publica un video de demostración en bucle en una sala. Debido a la forma en que se codificó el video (fotogramas clave cada 3 s),
hay un pequeño retraso antes de que el navegador tenga suficientes datos para comenzar a renderizar los fotogramas. Es un efecto propio de
la simulación.

### Añadir un agente

Los agentes se unen a las salas como participantes, igual que un navegador o un teléfono. Sigue la
[guía rápida de Voice AI](https://docs.livekit.io/agents/start/voice-ai/) para crear uno. Un agente se conecta a un servidor alojado por ti de la
misma manera que se conecta a LiveKit Cloud; si no utilizas Cloud, usa
[plugins de modelos](https://docs.livekit.io/agents/models/#plugins) en lugar de LiveKit Inference.

## Despliegue

### Usar LiveKit Cloud

LiveKit Cloud es la forma más rápida y fiable de ejecutar LiveKit. Funciona en más de 19 regiones con una disponibilidad del 99,99 % y añade
alojamiento de agentes, inferencia de modelos, telefonía y observabilidad sobre el servidor. El plan Build es gratuito y no requiere
tarjeta de crédito.

Regístrate en [LiveKit Cloud](https://cloud.livekit.io/).

### Autohospedaje

Consulta nuestra [documentación de despliegue](https://docs.livekit.io/transport/self-hosting/) para obtener más información. Disponemos de
[imágenes Docker oficiales](https://hub.docker.com/r/livekit/livekit-server) y [charts de Helm](https://github.com/livekit/livekit-helm).

## Compilar desde el código fuente

Requisitos previos:

-   Tener Go 1.26+ instalado
-   Tener GOPATH/bin en tu PATH

A continuación, ejecuta:

```shell
git clone https://github.com/livekit/livekit
cd livekit
./bootstrap.sh
mage
```

## Contribuir

¡Agradecemos tus contribuciones para mejorar LiveKit! Únete a nosotros
[en Slack](http://livekit.io/join-slack) o en la [Comunidad de desarrolladores](https://community.livekit.io) para hablar de tus
ideas y solicitudes de cambios.

## Licencia

El servidor LiveKit está licenciado bajo Apache License v2.0.

<!--BEGIN_REPO_NAV-->
<br/><table>
<thead><tr><th colspan="2">Ecosistema LiveKit</th></tr></thead>
<tbody>
<tr><td>SDK de agentes</td><td><a href="https://github.com/livekit/agents">Python</a> · <a href="https://github.com/livekit/agents-js">Node.js</a></td></tr><tr></tr>
<tr><td>SDK de LiveKit</td><td><a href="https://github.com/livekit/client-sdk-js">Navegador</a> · <a href="https://github.com/livekit/client-sdk-swift">Swift</a> · <a href="https://github.com/livekit/client-sdk-android">Android</a> · <a href="https://github.com/livekit/client-sdk-flutter">Flutter</a> · <a href="https://github.com/livekit/client-sdk-react-native">React Native</a> · <a href="https://github.com/livekit/rust-sdks">Rust</a> · <a href="https://github.com/livekit/node-sdks">Node.js</a> · <a href="https://github.com/livekit/python-sdks">Python</a> · <a href="https://github.com/livekit/client-sdk-unity">Unity</a> · <a href="https://github.com/livekit/client-sdk-unity-web">Unity (WebGL)</a> · <a href="https://github.com/livekit/client-sdk-esp32">ESP32</a> · <a href="https://github.com/livekit/client-sdk-cpp">C++</a></td></tr><tr></tr>
<tr><td>Robótica</td><td><a href="https://github.com/livekit/portal">Portal</a> · <a href="https://github.com/livekit/ros-portal">Portal para ROS</a></td></tr><tr></tr>
<tr><td>Aplicaciones iniciales</td><td><a href="https://github.com/livekit-examples/agent-starter-python">Agente Python</a> · <a href="https://github.com/livekit-examples/agent-starter-node">Agente TypeScript</a> · <a href="https://github.com/livekit-examples/agent-starter-react">Aplicación React</a> · <a href="https://github.com/livekit-examples/agent-starter-swift">Aplicación SwiftUI</a> · <a href="https://github.com/livekit-examples/agent-starter-android">Aplicación Android</a> · <a href="https://github.com/livekit-examples/agent-starter-flutter">Aplicación Flutter</a> · <a href="https://github.com/livekit-examples/agent-starter-react-native">Aplicación React Native</a> · <a href="https://github.com/livekit-examples/agent-starter-embed">Incrustación web</a></td></tr><tr></tr>
<tr><td>Componentes de UI</td><td><a href="https://github.com/livekit/components-js">React</a> · <a href="https://github.com/livekit/components-android">Android Compose</a> · <a href="https://github.com/livekit/components-swift">SwiftUI</a> · <a href="https://github.com/livekit/components-flutter">Flutter</a></td></tr><tr></tr>
<tr><td>API de servidor</td><td><a href="https://github.com/livekit/node-sdks">Node.js</a> · <a href="https://github.com/livekit/server-sdk-go">Golang</a> · <a href="https://github.com/livekit/server-sdk-ruby">Ruby</a> · <a href="https://github.com/livekit/server-sdk-kotlin">Java/Kotlin</a> · <a href="https://github.com/livekit/python-sdks">Python</a> · <a href="https://github.com/livekit/rust-sdks">Rust</a> · <a href="https://github.com/agence104/livekit-server-sdk-php">PHP (comunidad)</a> · <a href="https://github.com/pabloFuente/livekit-server-sdk-dotnet">.NET (comunidad)</a></td></tr><tr></tr>
<tr><td>Recursos</td><td><a href="https://docs.livekit.io">Documentación</a> · <a href="https://docs.livekit.io/mcp">Servidor MCP de documentación</a> · <a href="https://github.com/livekit/livekit-cli">CLI</a> · <a href="https://cloud.livekit.io">LiveKit Cloud</a></td></tr><tr></tr>
<tr><td>Servidor OSS de LiveKit</td><td><b>Servidor LiveKit</b> · <a href="https://github.com/livekit/egress">Egress</a> · <a href="https://github.com/livekit/sip">SIP</a></td></tr><tr></tr>
<tr><td>Comunidad</td><td><a href="https://community.livekit.io">Comunidad de desarrolladores</a> · <a href="https://livekit.io/join-slack">Slack</a> · <a href="https://x.com/livekit">X</a> · <a href="https://www.youtube.com/@livekit_io">YouTube</a></td></tr>
</tbody>
</table>
<!--END_REPO_NAV-->
