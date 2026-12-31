# syntax=docker/dockerfile:1.7

#   Copyright 2026 Docker Compose CLI authors

#   Licensed under the Apache License, Version 2.0 (the "License");
#   you may not use this file except in compliance with the License.
#   You may obtain a copy of the License at

#       http://www.apache.org/licenses/LICENSE-2.0

#   Unless required by applicable law or agreed to in writing, software
#   distributed under the License is distributed on an "AS IS" BASIS,
#   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#   See the License for the specific language governing permissions and
#   limitations under the License.

FROM denoland/deno:ubuntu

WORKDIR /app
ENV DENO_NO_UPDATE_CHECK=1

RUN chown deno:deno /app
USER deno

COPY --chown=deno:deno package.json deno.json deno.lock ./
RUN --mount=type=cache,target=/deno-dir,uid=1993,gid=1993 \
	deno install --frozen --allow-scripts=npm:esbuild

COPY --chown=deno:deno . .

RUN --mount=type=cache,target=/deno-dir,uid=1993,gid=1993 \
	deno task prepare
EXPOSE 5173

CMD ["task", "dev", "--host", "0.0.0.0"]
